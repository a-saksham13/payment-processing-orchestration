package store

import (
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
