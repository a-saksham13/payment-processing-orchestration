package store

import (
	"fmt"
	"testing"
	"time"

	"github.com/example/payrail/internal/domain"
)

func TestClaimProcessingPaymentIntentsEnforcesEligibilityAndOwnership(t *testing.T) {
	repo := NewMemoryRepository()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	intent := domain.PaymentIntent{
		Version: 1, ID: "pi_reconcile_claim", Object: "payment_intent",
		CustomerID: "cus_reconcile_claim", MerchantID: domain.DemoMerchantID,
		Amount: 1000, Currency: "INR", Status: domain.StatusProcessing,
		CaptureMethod: domain.CaptureAutomatic, ConfirmationMethod: domain.ConfirmationAutomatic,
		CreatedAt: now, UpdatedAt: now, ReconcileAfter: now.Add(time.Minute),
	}
	if err := repo.CreatePaymentIntent(intent); err != nil {
		t.Fatal(err)
	}

	beforeEligible, err := repo.ClaimProcessingPaymentIntents("worker-a", 10, time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(beforeEligible) != 0 {
		t.Fatalf("claimed %d operations before their eligibility timestamp", len(beforeEligible))
	}

	dueAt := now.Add(time.Minute)
	first, err := repo.ClaimProcessingPaymentIntents("worker-a", 10, time.Minute, dueAt)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 1 || first[0].ID != intent.ID {
		t.Fatalf("worker-a claim = %#v, want the one due payment", first)
	}

	second, err := repo.ClaimProcessingPaymentIntents("worker-b", 10, time.Minute, dueAt)
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != 0 {
		t.Fatalf("worker-b also claimed an actively leased payment: %#v", second)
	}

	if err := repo.ReleaseProcessingPaymentIntentClaim(intent.ID, "worker-a"); err != nil {
		t.Fatal(err)
	}
	second, err = repo.ClaimProcessingPaymentIntents("worker-b", 10, time.Minute, dueAt)
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != 1 {
		t.Fatalf("worker-b claim after release returned %d items, want 1", len(second))
	}
}

func TestProcessingPaymentClaimCanBeRecoveredAfterLeaseExpiry(t *testing.T) {
	repo := NewMemoryRepository()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	intent := domain.PaymentIntent{
		Version: 1, ID: "pi_reconcile_expiry", Object: "payment_intent",
		CustomerID: "cus_reconcile_expiry", MerchantID: domain.DemoMerchantID,
		Amount: 1000, Currency: "INR", Status: domain.StatusProcessing,
		CaptureMethod: domain.CaptureAutomatic, ConfirmationMethod: domain.ConfirmationAutomatic,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := repo.CreatePaymentIntent(intent); err != nil {
		t.Fatal(err)
	}
	claimed, err := repo.ClaimProcessingPaymentIntents("worker-crashed", 10, time.Minute, now)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("initial claim = %d items, error %v", len(claimed), err)
	}

	recovered, err := repo.ClaimProcessingPaymentIntents("worker-recovery", 10, time.Minute, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(recovered) != 1 || recovered[0].ID != intent.ID {
		t.Fatalf("recovery claim = %#v, want the expired lease", recovered)
	}
	// The old owner must not be able to clear the new worker's lease.
	if err := repo.ReleaseProcessingPaymentIntentClaim(intent.ID, "worker-crashed"); err != nil {
		t.Fatal(err)
	}
	stillLeased, err := repo.ClaimProcessingPaymentIntents("worker-third", 10, time.Minute, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(stillLeased) != 0 {
		t.Fatalf("stale owner released a replacement lease: %#v", stillLeased)
	}
}

func TestDeferProcessingPaymentIntentReconciliationUsesExponentialBackoff(t *testing.T) {
	repo := NewMemoryRepository()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	intent := domain.PaymentIntent{
		Version: 1, ID: "pi_reconcile_backoff", Object: "payment_intent",
		CustomerID: "cus_reconcile_backoff", MerchantID: domain.DemoMerchantID,
		Amount: 1000, Currency: "INR", Status: domain.StatusProcessing,
		CaptureMethod: domain.CaptureAutomatic, ConfirmationMethod: domain.ConfirmationAutomatic,
		CreatedAt: now, UpdatedAt: now, ReconcileAfter: now,
	}
	if err := repo.CreatePaymentIntent(intent); err != nil {
		t.Fatal(err)
	}

	wantDelays := []time.Duration{
		5 * time.Second,
		10 * time.Second,
		20 * time.Second,
		40 * time.Second,
		80 * time.Second,
		160 * time.Second,
		5 * time.Minute,
		5 * time.Minute, // The cap remains in effect for subsequent failures.
	}
	for attempt, delay := range wantDelays {
		workerID := fmt.Sprintf("worker-%d", attempt)
		claimed, err := repo.ClaimProcessingPaymentIntents(workerID, 10, time.Minute, now)
		if err != nil || len(claimed) != 1 {
			t.Fatalf("attempt %d claim = %d items, error %v", attempt+1, len(claimed), err)
		}
		if err := repo.DeferProcessingPaymentIntentReconciliation(intent.ID, workerID, now); err != nil {
			t.Fatalf("attempt %d defer: %v", attempt+1, err)
		}
		stored, err := repo.GetPaymentIntent(intent.ID)
		if err != nil {
			t.Fatal(err)
		}
		wantDue := now.Add(delay)
		if !stored.ReconcileAfter.Equal(wantDue) {
			t.Fatalf("attempt %d retry scheduled at %s, want %s", attempt+1, stored.ReconcileAfter, wantDue)
		}

		beforeDue, err := repo.ClaimProcessingPaymentIntents("too-early", 10, time.Minute, wantDue.Add(-time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		if len(beforeDue) != 0 {
			t.Fatalf("attempt %d was claimable before its backoff elapsed", attempt+1)
		}
		now = wantDue
	}
}
