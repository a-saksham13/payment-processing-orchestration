//go:build postgres

package store

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/example/payrail/internal/domain"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// TestPostgresPaymentIntentOptimisticConcurrency is an opt-in integration test.
// It requires PAYRAIL_TEST_DATABASE_URL to point to a dedicated disposable DB.
func TestPostgresPaymentIntentOptimisticConcurrency(t *testing.T) {
	databaseURL := os.Getenv("PAYRAIL_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("set PAYRAIL_TEST_DATABASE_URL to run PostgreSQL integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	repoA, err := OpenPostgresRepository(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	repoB, err := OpenPostgresRepository(ctx, databaseURL)
	if err != nil {
		_ = repoA.Close()
		t.Fatal(err)
	}

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	intentID := "pi_cas_it_" + suffix
	methodID := "pm_cas_it_" + suffix
	eventID := "evt_cas_it_" + suffix
	now := time.Now().UTC()

	defer func() {
		_, _ = repoA.db.Exec(`DELETE FROM outbox_events WHERE id=$1`, eventID)
		_, _ = repoA.db.Exec(`DELETE FROM payment_intents WHERE id=$1`, intentID)
		_, _ = repoA.db.Exec(`DELETE FROM payment_methods WHERE id=$1`, methodID)
		_ = repoB.Close()
		_ = repoA.Close()
	}()

	method := domain.PaymentMethod{
		ID: methodID, Object: "payment_method", Type: domain.PaymentMethodCard,
		CustomerID: "cus_cas_it", TestScenario: domain.ScenarioSuccess,
		Brand: "visa", Last4: "4242", CreatedAt: now,
	}
	if err := repoA.CreatePaymentMethod(method); err != nil {
		t.Fatal(err)
	}
	intent := domain.PaymentIntent{
		Version: 1, ID: intentID, Object: "payment_intent", CustomerID: method.CustomerID,
		MerchantID: domain.DemoMerchantID, Amount: 49900, Currency: "INR",
		Status: domain.StatusRequiresPaymentMethod, CaptureMethod: domain.CaptureAutomatic,
		ConfirmationMethod: domain.ConfirmationAutomatic, CreatedAt: now, UpdatedAt: now,
	}
	event := domain.OutboxEvent{
		ID: eventID, Type: "payment_intent.created", AggregateID: intentID,
		Payload: []byte(`{"id":"` + eventID + `","type":"payment_intent.created"}`),
		Status:  domain.OutboxPending, CreatedAt: now, AvailableAt: now,
	}
	if err := repoA.CreatePaymentIntentWithEvent(intent, event); err != nil {
		t.Fatal(err)
	}

	firstRead, err := repoA.GetPaymentIntent(intentID)
	if err != nil {
		t.Fatal(err)
	}
	staleRead, err := repoB.GetPaymentIntent(intentID)
	if err != nil {
		t.Fatal(err)
	}
	if firstRead.Version != 1 || staleRead.Version != 1 {
		t.Fatalf("initial revisions = %d and %d, want 1", firstRead.Version, staleRead.Version)
	}

	firstRead.Status = domain.StatusProcessing
	firstRead.UpdatedAt = time.Now().UTC()
	if err := repoA.SavePaymentState(firstRead, nil, nil); err != nil {
		t.Fatalf("first revision update failed: %v", err)
	}

	staleRead.Status = domain.StatusCanceled
	staleRead.UpdatedAt = time.Now().UTC()
	if err := repoB.SavePaymentState(staleRead, nil, nil); err != ErrConflict {
		t.Fatalf("stale update error = %v, want ErrConflict", err)
	}

	stored, err := repoA.GetPaymentIntent(intentID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != domain.StatusProcessing || stored.Version != 2 {
		t.Fatalf("stored state = %s at version %d, want processing at version 2", stored.Status, stored.Version)
	}

	// A duplicate event ID makes the second half of this transaction fail.
	// The preceding PaymentIntent update must roll back with it.
	duplicateEvent := event
	duplicateEvent.Type = "payment_intent.canceled"
	duplicateEvent.Payload = []byte(`{"id":"` + eventID + `","type":"payment_intent.canceled"}`)
	stored.Status = domain.StatusCanceled
	stored.UpdatedAt = time.Now().UTC()
	if err := repoA.SavePaymentState(stored, nil, &duplicateEvent); err == nil {
		t.Fatal("expected duplicate outbox event to fail")
	}
	storedAfterRollback, err := repoA.GetPaymentIntent(intentID)
	if err != nil {
		t.Fatal(err)
	}
	if storedAfterRollback.Status != domain.StatusProcessing || storedAfterRollback.Version != 2 {
		t.Fatalf("failed transaction partially updated PaymentIntent: status=%s version=%d", storedAfterRollback.Status, storedAfterRollback.Version)
	}
}

// TestPostgresReconciliationClaimsAreExclusive verifies that two repository
// instances cannot claim the same eligible processing PaymentIntent.
func TestPostgresReconciliationClaimsAreExclusive(t *testing.T) {
	databaseURL := os.Getenv("PAYRAIL_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("set PAYRAIL_TEST_DATABASE_URL to run PostgreSQL integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	repoA, err := OpenPostgresRepository(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	repoB, err := OpenPostgresRepository(ctx, databaseURL)
	if err != nil {
		_ = repoA.Close()
		t.Fatal(err)
	}

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	intentID := "pi_reconcile_claim_it_" + suffix
	now := time.Now().UTC().Add(-time.Minute)
	defer func() {
		_, _ = repoA.db.Exec(`DELETE FROM payment_intents WHERE id=$1`, intentID)
		_ = repoB.Close()
		_ = repoA.Close()
	}()
	intent := domain.PaymentIntent{
		Version: 1, ID: intentID, Object: "payment_intent", CustomerID: "cus_reconcile_claim_it",
		MerchantID: domain.DemoMerchantID, Amount: 1000, Currency: "INR",
		Status: domain.StatusProcessing, CaptureMethod: domain.CaptureAutomatic,
		ConfirmationMethod: domain.ConfirmationAutomatic, CreatedAt: now, UpdatedAt: now,
		ReconcileAfter: now,
	}
	if err := repoA.CreatePaymentIntent(intent); err != nil {
		t.Fatal(err)
	}

	claimedA, err := repoA.ClaimProcessingPaymentIntents("worker-a", 10, time.Minute, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if len(claimedA) != 1 || claimedA[0].ID != intentID {
		t.Fatalf("repoA claim = %#v, want payment %s", claimedA, intentID)
	}
	claimedB, err := repoB.ClaimProcessingPaymentIntents("worker-b", 10, time.Minute, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if len(claimedB) != 0 {
		t.Fatalf("repoB also claimed active lease: %#v", claimedB)
	}
	if err := repoA.ReleaseProcessingPaymentIntentClaim(intentID, "worker-a"); err != nil {
		t.Fatal(err)
	}
	claimedB, err = repoB.ClaimProcessingPaymentIntents("worker-b", 10, time.Minute, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if len(claimedB) != 1 || claimedB[0].ID != intentID {
		t.Fatalf("repoB did not claim after release: %#v", claimedB)
	}
	// Exercise every step of the persisted PostgreSQL backoff schedule. Use
	// microsecond precision because PostgreSQL TIMESTAMPTZ stores microseconds.
	deferredAt := time.Now().UTC().Truncate(time.Microsecond)
	workerID := "worker-b"
	if err := repoB.DeferProcessingPaymentIntentReconciliation(intentID, workerID, deferredAt); err != nil {
		t.Fatalf("defer processing intent: %v", err)
	}
	wantDelays := []time.Duration{
		5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second,
		80 * time.Second, 160 * time.Second, 5 * time.Minute, 5 * time.Minute,
	}
	deferTime := deferredAt
	for attempt, delay := range wantDelays {
		stored, err := repoA.GetPaymentIntent(intentID)
		if err != nil {
			t.Fatal(err)
		}
		wantDue := deferTime.Add(delay)
		if !stored.ReconcileAfter.Equal(wantDue) {
			t.Fatalf("attempt %d retry due at %s, want %s", attempt+1, stored.ReconcileAfter, wantDue)
		}
		var persistedFailures int
		if err := repoA.db.QueryRow(`SELECT reconciliation_failures FROM payment_intents WHERE id=$1`, intentID).Scan(&persistedFailures); err != nil {
			t.Fatalf("read persisted reconciliation failure count: %v", err)
		}
		if wantFailures := attempt + 1; persistedFailures != wantFailures {
			t.Fatalf("attempt %d persisted failure count = %d, want %d", attempt+1, persistedFailures, wantFailures)
		}
		tooEarly, err := repoA.ClaimProcessingPaymentIntents("worker-too-early", 10, time.Minute, wantDue.Add(-time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		if len(tooEarly) != 0 {
			t.Fatalf("attempt %d claimed processing intent before backoff elapsed: %#v", attempt+1, tooEarly)
		}
		claimed, err := repoA.ClaimProcessingPaymentIntents("worker-a", 10, time.Minute, wantDue)
		if err != nil {
			t.Fatal(err)
		}
		if len(claimed) != 1 || claimed[0].ID != intentID {
			t.Fatalf("attempt %d did not reclaim intent after backoff: %#v", attempt+1, claimed)
		}
		if attempt == len(wantDelays)-1 {
			break
		}
		workerID = "worker-a"
		deferTime = wantDue
		if err := repoA.DeferProcessingPaymentIntentReconciliation(intentID, workerID, deferTime); err != nil {
			t.Fatalf("attempt %d defer processing intent: %v", attempt+2, err)
		}
	}
	if err := repoA.ReleaseProcessingPaymentIntentClaim(intentID, "worker-a"); err != nil {
		t.Fatalf("release final reconciliation claim: %v", err)
	}
}
