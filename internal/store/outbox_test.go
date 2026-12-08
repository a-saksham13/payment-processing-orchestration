package store

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/example/payrail/internal/domain"
)

func TestCreatePaymentIntentWithEventStoresBoth(t *testing.T) {
	repo := NewMemoryRepository()
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	intent := domain.PaymentIntent{
		ID: "pi_outbox_test", Object: "payment_intent", CustomerID: "cus_test",
		Amount: 49900, Currency: "INR", Status: domain.StatusRequiresPaymentMethod,
		CaptureMethod: domain.CaptureAutomatic, ConfirmationMethod: domain.ConfirmationAutomatic,
		CreatedAt: now, UpdatedAt: now,
	}
	event := domain.OutboxEvent{
		ID: "evt_created", Type: "payment_intent.created", AggregateID: intent.ID,
		Payload: []byte(`{"id":"evt_created","type":"payment_intent.created"}`), CreatedAt: now,
		AvailableAt: now,
	}
	if err := repo.CreatePaymentIntentWithEvent(intent, event); err != nil {
		t.Fatalf("CreatePaymentIntentWithEvent() error = %v", err)
	}
	if _, err := repo.GetPaymentIntent(intent.ID); err != nil {
		t.Fatalf("payment intent was not stored: %v", err)
	}
	events, err := repo.ListOutboxEvents(10)
	if err != nil || len(events) != 1 || events[0].ID != event.ID {
		t.Fatalf("unexpected outbox events: %#v, err=%v", events, err)
	}
}

func TestSavePaymentStateRejectsMismatchedAttemptWithoutPartialWrite(t *testing.T) {
	repo := NewMemoryRepository()
	now := time.Now().UTC()
	intent := domain.PaymentIntent{
		ID: "pi_atomic", Object: "payment_intent", CustomerID: "cus_test",
		Amount: 1000, Currency: "INR", Status: domain.StatusRequiresPaymentMethod,
		CaptureMethod: domain.CaptureAutomatic, ConfirmationMethod: domain.ConfirmationAutomatic,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := repo.CreatePaymentIntent(intent); err != nil {
		t.Fatal(err)
	}

	updated := intent.Clone()
	updated.Status = domain.StatusSucceeded
	attempt := domain.PaymentAttempt{ID: "pat_wrong", PaymentIntentID: "pi_someone_else"}
	event := domain.OutboxEvent{ID: "evt_should_not_exist", Type: "payment_intent.succeeded", AggregateID: intent.ID, Payload: []byte(`{}`), CreatedAt: now}
	if err := repo.SavePaymentState(updated, &attempt, &event); err == nil {
		t.Fatal("SavePaymentState() expected a mismatch error")
	}
	stored, err := repo.GetPaymentIntent(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != domain.StatusRequiresPaymentMethod {
		t.Fatalf("intent was partially updated: status=%s", stored.Status)
	}
	events, err := repo.ListOutboxEvents(10)
	if err != nil || len(events) != 0 {
		t.Fatalf("event was partially inserted: %#v, err=%v", events, err)
	}
}

func TestOutboxClaimRetryAndLeaseOwnership(t *testing.T) {
	repo := NewMemoryRepository()
	now := time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)
	intent := domain.PaymentIntent{ID: "pi_worker_test", Object: "payment_intent", CustomerID: "cus_test", Amount: 100, Currency: "INR", CreatedAt: now, UpdatedAt: now}
	event := domain.OutboxEvent{ID: "evt_worker_test", Type: "payment_intent.created", AggregateID: intent.ID, Payload: []byte(`{"data":{}}`), CreatedAt: now, AvailableAt: now}
	if err := repo.CreatePaymentIntentWithEvent(intent, event); err != nil {
		t.Fatal(err)
	}

	claimed, err := repo.ClaimOutboxEvents("worker-a", 10, time.Minute, now)
	if err != nil || len(claimed) != 1 || claimed[0].Attempts != 1 {
		t.Fatalf("first claim = %#v, err=%v", claimed, err)
	}
	if err := repo.MarkOutboxEventDelivered(event.ID, "worker-b", now.Add(time.Second)); err == nil {
		t.Fatal("a worker that does not own the lease must not acknowledge the event")
	}
	if err := repo.RetryOutboxEvent(event.ID, "worker-a", "temporary endpoint error", now.Add(2*time.Minute), now.Add(time.Second)); err != nil {
		t.Fatalf("RetryOutboxEvent() error = %v", err)
	}
	tooEarly, err := repo.ClaimOutboxEvents("worker-b", 10, time.Minute, now.Add(time.Minute))
	if err != nil || len(tooEarly) != 0 {
		t.Fatalf("event should not be claimable before available_at: %#v, err=%v", tooEarly, err)
	}
	claimedAgain, err := repo.ClaimOutboxEvents("worker-b", 10, time.Minute, now.Add(2*time.Minute))
	if err != nil || len(claimedAgain) != 1 || claimedAgain[0].Attempts != 2 {
		t.Fatalf("second claim = %#v, err=%v", claimedAgain, err)
	}
	if err := repo.MarkOutboxEventDelivered(event.ID, "worker-b", now.Add(2*time.Minute+time.Second)); err != nil {
		t.Fatalf("MarkOutboxEventDelivered() error = %v", err)
	}
	stored, _ := repo.ListOutboxEvents(10)
	if stored[0].Status != domain.OutboxDelivered || stored[0].PublishedAt == nil {
		t.Fatalf("event not marked delivered: %#v", stored[0])
	}
	var envelope map[string]any
	if err := json.Unmarshal(stored[0].Payload, &envelope); err != nil {
		t.Fatalf("outbox payload is not valid JSON: %v", err)
	}
}

func TestOutboxExpiredLeaseCanBeReclaimedButOldWorkerCannotAcknowledge(t *testing.T) {
	repo := NewMemoryRepository()
	now := time.Now().UTC()
	intent := domain.PaymentIntent{ID: "pi_expired_lease", Object: "payment_intent", CustomerID: "cus_test", Amount: 100, Currency: "INR", CreatedAt: now, UpdatedAt: now}
	event := domain.OutboxEvent{ID: "evt_expired_lease", Type: "payment_intent.created", AggregateID: intent.ID, Payload: []byte(`{"id":"evt_expired_lease"}`), CreatedAt: now, AvailableAt: now}
	if err := repo.CreatePaymentIntentWithEvent(intent, event); err != nil {
		t.Fatal(err)
	}
	first, err := repo.ClaimOutboxEvents("worker-a", 1, time.Minute, now)
	if err != nil || len(first) != 1 {
		t.Fatalf("first claim = %#v, err=%v", first, err)
	}
	second, err := repo.ClaimOutboxEvents("worker-b", 1, time.Minute, now.Add(time.Minute))
	if err != nil || len(second) != 1 || second[0].Attempts != 2 {
		t.Fatalf("reclaim = %#v, err=%v", second, err)
	}
	if err := repo.MarkOutboxEventDelivered(event.ID, "worker-a", now.Add(time.Minute+time.Second)); err == nil {
		t.Fatal("expired lease owner must not acknowledge a re-leased event")
	}
	if err := repo.MarkOutboxEventDelivered(event.ID, "worker-b", now.Add(time.Minute+2*time.Second)); err != nil {
		t.Fatalf("current lease owner failed to acknowledge: %v", err)
	}
}

func TestSavePaymentStateRejectsStaleVersion(t *testing.T) {
	repo := NewMemoryRepository()
	now := time.Now().UTC()
	intent := domain.PaymentIntent{
		ID: "pi_versioned", Object: "payment_intent", CustomerID: "cus_test",
		MerchantID: domain.DemoMerchantID, Amount: 1000, Currency: "INR",
		Status: domain.StatusRequiresPaymentMethod, CaptureMethod: domain.CaptureAutomatic,
		ConfirmationMethod: domain.ConfirmationAutomatic, CreatedAt: now, UpdatedAt: now,
	}
	if err := repo.CreatePaymentIntent(intent); err != nil {
		t.Fatal(err)
	}
	firstRead, err := repo.GetPaymentIntent(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	staleRead, err := repo.GetPaymentIntent(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if firstRead.Version != 1 || staleRead.Version != 1 {
		t.Fatalf("initial versions = %d and %d, want 1", firstRead.Version, staleRead.Version)
	}

	firstRead.Status = domain.StatusProcessing
	if err := repo.SavePaymentState(firstRead, nil, nil); err != nil {
		t.Fatalf("first SavePaymentState() error = %v", err)
	}

	staleRead.Status = domain.StatusCanceled
	if err := repo.SavePaymentState(staleRead, nil, nil); err != ErrConflict {
		t.Fatalf("stale SavePaymentState() error = %v, want ErrConflict", err)
	}

	stored, err := repo.GetPaymentIntent(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != domain.StatusProcessing || stored.Version != 2 {
		t.Fatalf("stale update overwrote current state: status=%s version=%d", stored.Status, stored.Version)
	}
}
