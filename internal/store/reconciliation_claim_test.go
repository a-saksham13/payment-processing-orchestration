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

func TestPendingRefundClaimsRespectEligibilityOwnershipAndBackoff(t *testing.T) {
	repo := NewMemoryRepository()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	refund := domain.Refund{
		ID: "re_reconcile_claim", Status: domain.RefundPending,
		CreatedAt: now, UpdatedAt: now, ReconcileAfter: now.Add(time.Minute),
	}
	repo.refunds[refund.ID] = refund

	beforeDue, err := repo.ClaimPendingRefunds("worker-early", 10, time.Minute, now)
	if err != nil || len(beforeDue) != 0 {
		t.Fatalf("claim before eligibility = %d refunds, error=%v; want none", len(beforeDue), err)
	}

	dueAt := now.Add(time.Minute)
	claimedA, err := repo.ClaimPendingRefunds("worker-a", 10, time.Minute, dueAt)
	if err != nil || len(claimedA) != 1 || claimedA[0].ID != refund.ID {
		t.Fatalf("worker-a claim = %#v, error=%v", claimedA, err)
	}
	claimedB, err := repo.ClaimPendingRefunds("worker-b", 10, time.Minute, dueAt)
	if err != nil || len(claimedB) != 0 {
		t.Fatalf("worker-b claim while lease active = %#v, error=%v", claimedB, err)
	}

	leaseExpiry := dueAt.Add(time.Minute)
	claimedB, err = repo.ClaimPendingRefunds("worker-b", 10, time.Minute, leaseExpiry)
	if err != nil || len(claimedB) != 1 {
		t.Fatalf("worker-b claim after lease expiry = %#v, error=%v", claimedB, err)
	}
	if err := repo.ReleasePendingRefundClaim(refund.ID, "worker-a"); err != nil {
		t.Fatal(err)
	}
	claimedC, err := repo.ClaimPendingRefunds("worker-c", 10, time.Minute, leaseExpiry)
	if err != nil || len(claimedC) != 0 {
		t.Fatalf("stale owner released replacement lease: %#v, error=%v", claimedC, err)
	}

	wantDelays := []time.Duration{
		5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second,
		80 * time.Second, 160 * time.Second, 5 * time.Minute, 5 * time.Minute,
	}
	deferTime := leaseExpiry
	workerID := "worker-b"
	for attempt, delay := range wantDelays {
		if err := repo.DeferPendingRefundReconciliation(refund.ID, workerID, deferTime); err != nil {
			t.Fatalf("attempt %d defer: %v", attempt+1, err)
		}
		stored := repo.refunds[refund.ID]
		wantDue := deferTime.Add(delay)
		if !stored.ReconcileAfter.Equal(wantDue) {
			t.Fatalf("attempt %d due=%s, want %s", attempt+1, stored.ReconcileAfter, wantDue)
		}
		if stored.ReconciliationFailures != attempt+1 {
			t.Fatalf("attempt %d failure count=%d, want %d", attempt+1, stored.ReconciliationFailures, attempt+1)
		}
		if stored.ReconciliationLockedBy != "" || !stored.ReconciliationLockedUntil.IsZero() {
			t.Fatalf("attempt %d did not release the claim: %#v", attempt+1, stored)
		}
		tooEarly, err := repo.ClaimPendingRefunds("too-early", 10, time.Minute, wantDue.Add(-time.Millisecond))
		if err != nil || len(tooEarly) != 0 {
			t.Fatalf("attempt %d claimed before backoff: %#v, error=%v", attempt+1, tooEarly, err)
		}
		claimed, err := repo.ClaimPendingRefunds("worker-a", 10, time.Minute, wantDue)
		if err != nil || len(claimed) != 1 || claimed[0].ID != refund.ID {
			t.Fatalf("attempt %d claim after backoff=%#v, error=%v", attempt+1, claimed, err)
		}
		workerID = "worker-a"
		deferTime = wantDue
	}

	// A stale worker cannot release a lease that another worker has acquired.
	if err := repo.ReleasePendingRefundClaim(refund.ID, "worker-old"); err != nil {
		t.Fatal(err)
	}
	claimedC, err = repo.ClaimPendingRefunds("worker-c", 10, time.Minute, deferTime)
	if err != nil || len(claimedC) != 0 {
		t.Fatalf("stale worker released active lease: %#v, error=%v", claimedC, err)
	}
}

func TestMarkRefundReconciliationEligibleOnlyChangesPendingRefund(t *testing.T) {
	repo := NewMemoryRepository()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	refund := domain.Refund{
		ID: "re_mark_due", Status: domain.RefundPending,
		CreatedAt: now, UpdatedAt: now, ReconcileAfter: now.Add(time.Minute),
	}
	repo.refunds[refund.ID] = refund
	if err := repo.MarkRefundReconciliationEligible(refund.ID, now); err != nil {
		t.Fatal(err)
	}
	if got := repo.refunds[refund.ID].ReconcileAfter; !got.Equal(now) {
		t.Fatalf("eligible at %s, want %s", got, now)
	}

	refund.Status = domain.RefundSucceeded
	refund.ReconcileAfter = now.Add(time.Hour)
	repo.refunds[refund.ID] = refund
	if err := repo.MarkRefundReconciliationEligible(refund.ID, now); err != nil {
		t.Fatal(err)
	}
	if got := repo.refunds[refund.ID].ReconcileAfter; !got.Equal(now.Add(time.Hour)) {
		t.Fatalf("completed refund eligibility changed to %s", got)
	}
}
