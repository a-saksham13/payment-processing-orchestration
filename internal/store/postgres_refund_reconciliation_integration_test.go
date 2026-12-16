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

// TestPostgresRefundReconciliationClaimsAndCompletionAreIdempotent exercises
// the refund eligibility, lease, persisted retry schedule, and finalization
// invariants against two independent PostgreSQL repository connections.
func TestPostgresRefundReconciliationClaimsAndCompletionAreIdempotent(t *testing.T) {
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
	intentID := "pi_refund_reconcile_it_" + suffix
	captureID := "cap_refund_reconcile_it_" + suffix
	processorCaptureID := "pcap_refund_reconcile_it_" + suffix
	refundID := "re_refund_reconcile_it_" + suffix
	reserveEventID := "evt_refund_reconcile_reserve_it_" + suffix
	completionEventID := "evt_refund_reconcile_complete_it_" + suffix
	journalID := "je_refund_reconcile_complete_it_" + suffix
	merchantID := domain.DemoMerchantID
	currency := "INR"
	now := time.Now().UTC().Truncate(time.Microsecond)

	defer func() {
		_, _ = repoA.db.Exec(`DELETE FROM outbox_events WHERE aggregate_id=$1`, refundID)
		_, _ = repoA.db.Exec(`DELETE FROM ledger_postings WHERE journal_entry_id IN (SELECT id FROM ledger_journal_entries WHERE reference_id=$1)`, refundID)
		_, _ = repoA.db.Exec(`DELETE FROM ledger_journal_entries WHERE reference_id=$1`, refundID)
		_, _ = repoA.db.Exec(`DELETE FROM refunds WHERE id=$1`, refundID)
		_, _ = repoA.db.Exec(`DELETE FROM captures WHERE id=$1`, captureID)
		_, _ = repoA.db.Exec(`DELETE FROM payment_intents WHERE id=$1`, intentID)
		_ = repoB.Close()
		_ = repoA.Close()
	}()

	intent := domain.PaymentIntent{
		Version: 1, ID: intentID, Object: "payment_intent", CustomerID: "cus_refund_reconcile_it",
		MerchantID: merchantID, Amount: 10000, Currency: currency, Status: domain.StatusSucceeded,
		CaptureMethod: domain.CaptureAutomatic, ConfirmationMethod: domain.ConfirmationAutomatic,
		AmountReceived: 10000, AmountRefundPending: 10000, CreatedAt: now, UpdatedAt: now,
	}
	if err := repoA.CreatePaymentIntent(intent); err != nil {
		t.Fatalf("create integration PaymentIntent: %v", err)
	}
	if _, err := repoA.db.Exec(`INSERT INTO captures (
		id, payment_intent_id, merchant_id, processor_capture_id, amount, fee_amount,
		net_amount, currency, captured_at
	) VALUES ($1,$2,$3,$4,$5,0,$5,$6,$7)`,
		captureID, intentID, merchantID, processorCaptureID, int64(10000), currency, now); err != nil {
		t.Fatalf("insert integration capture: %v", err)
	}
	reserveJournal := domain.LedgerJournalEntry{
		ID: "je_refund_reconcile_reserve_it_" + suffix, MerchantID: merchantID,
		ReferenceType: "refund_reserved", ReferenceID: refundID, Currency: currency,
		Description: "Integration refund reservation", CreatedAt: now,
		Lines: []domain.LedgerLine{
			{AccountCode: domain.AccountMerchantPending, OwnerID: merchantID, Debit: 10000},
			{AccountCode: domain.AccountMerchantRefundPayable, OwnerID: merchantID, Credit: 10000},
		},
	}
	reserveEvent := domain.OutboxEvent{
		ID: reserveEventID, Type: "refund.created", AggregateID: refundID,
		Payload: []byte(`{"id":"` + refundID + `","type":"refund.created"}`),
		Status:  domain.OutboxPending, CreatedAt: now, AvailableAt: now,
	}
	seedTx, err := repoA.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := lockFinancialAccounts(seedTx, reserveJournal, nil); err != nil {
		_ = seedTx.Rollback()
		t.Fatalf("lock reservation ledger accounts: %v", err)
	}
	if err := insertLedgerJournal(seedTx, reserveJournal); err != nil {
		_ = seedTx.Rollback()
		t.Fatalf("insert reservation journal: %v", err)
	}
	if err := insertOutboxEvent(seedTx, reserveEvent); err != nil {
		_ = seedTx.Rollback()
		t.Fatalf("insert reservation outbox event: %v", err)
	}
	if err := seedTx.Commit(); err != nil {
		t.Fatalf("commit reservation fixture: %v", err)
	}
	if _, err := repoA.db.Exec(`INSERT INTO refunds (
		id, payment_intent_id, capture_id, merchant_id, amount, currency, status,
		pending_reserved, available_reserved, created_at, updated_at, reconcile_after,
		reconciliation_failures
	) VALUES ($1,$2,$3,$4,$5,$6,$7,$5,0,$8,$8,$9,0)`,
		refundID, intentID, captureID, merchantID, int64(10000), currency,
		string(domain.RefundPending), now, now.Add(time.Minute)); err != nil {
		t.Fatalf("insert integration refund: %v", err)
	}

	beforeDue, err := repoA.ClaimPendingRefunds("refund-worker-early", 10, time.Minute, now)
	if err != nil || len(beforeDue) != 0 {
		t.Fatalf("claim before eligibility = %#v, error=%v; want none", beforeDue, err)
	}
	if err := repoA.MarkRefundReconciliationEligible(refundID, now); err != nil {
		t.Fatalf("mark refund eligible: %v", err)
	}

	claimedA, err := repoA.ClaimPendingRefunds("refund-worker-a", 10, time.Minute, now)
	if err != nil || len(claimedA) != 1 || claimedA[0].ID != refundID {
		t.Fatalf("worker A claim = %#v, error=%v", claimedA, err)
	}
	claimedB, err := repoB.ClaimPendingRefunds("refund-worker-b", 10, time.Minute, now)
	if err != nil || len(claimedB) != 0 {
		t.Fatalf("worker B claimed active lease: %#v, error=%v", claimedB, err)
	}

	// An expired lease can be reclaimed, and the old owner cannot clear it.
	expiry := now.Add(time.Minute)
	claimedB, err = repoB.ClaimPendingRefunds("refund-worker-b", 10, time.Minute, expiry)
	if err != nil || len(claimedB) != 1 || claimedB[0].ID != refundID {
		t.Fatalf("worker B did not recover expired lease: %#v, error=%v", claimedB, err)
	}
	if err := repoA.ReleasePendingRefundClaim(refundID, "refund-worker-a"); err != nil {
		t.Fatal(err)
	}
	stillLeased, err := repoA.ClaimPendingRefunds("refund-worker-c", 10, time.Minute, expiry)
	if err != nil || len(stillLeased) != 0 {
		t.Fatalf("stale owner released replacement lease: %#v, error=%v", stillLeased, err)
	}

	wantDelays := []time.Duration{
		5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second,
		80 * time.Second, 160 * time.Second, 5 * time.Minute, 5 * time.Minute,
	}
	deferTime := expiry
	workerID := "refund-worker-b"
	for attempt, delay := range wantDelays {
		if err := repoB.DeferPendingRefundReconciliation(refundID, workerID, deferTime); err != nil {
			t.Fatalf("attempt %d defer: %v", attempt+1, err)
		}
		stored, err := repoA.GetRefund(refundID)
		if err != nil {
			t.Fatal(err)
		}
		wantDue := deferTime.Add(delay)
		if !stored.ReconcileAfter.Equal(wantDue) {
			t.Fatalf("attempt %d retry due=%s, want %s", attempt+1, stored.ReconcileAfter, wantDue)
		}
		if stored.ReconciliationFailures != attempt+1 {
			t.Fatalf("attempt %d failure count=%d, want %d", attempt+1, stored.ReconciliationFailures, attempt+1)
		}
		tooEarly, err := repoA.ClaimPendingRefunds("refund-worker-early", 10, time.Minute, wantDue.Add(-time.Millisecond))
		if err != nil || len(tooEarly) != 0 {
			t.Fatalf("attempt %d claim before backoff: %#v, error=%v", attempt+1, tooEarly, err)
		}
		claimed, err := repoA.ClaimPendingRefunds("refund-worker-a", 10, time.Minute, wantDue)
		if err != nil || len(claimed) != 1 || claimed[0].ID != refundID {
			t.Fatalf("attempt %d claim after backoff: %#v, error=%v", attempt+1, claimed, err)
		}
		workerID = "refund-worker-a"
		deferTime = wantDue
	}

	completionJournal := domain.LedgerJournalEntry{
		ID: journalID, MerchantID: merchantID, ReferenceType: "refund_succeeded",
		ReferenceID: refundID, Currency: currency, Description: "Integration refund completion",
		CreatedAt: deferTime,
		Lines: []domain.LedgerLine{
			{AccountCode: domain.AccountMerchantRefundPayable, OwnerID: merchantID, Debit: 10000},
			{AccountCode: domain.AccountProcessorClearing, OwnerID: domain.SystemOwnerID, Credit: 10000},
		},
	}
	completionEvent := domain.OutboxEvent{
		ID: completionEventID, Type: "refund.updated", AggregateID: refundID,
		Payload: []byte(`{"id":"` + refundID + `","type":"refund.updated"}`),
		Status:  domain.OutboxPending, CreatedAt: deferTime, AvailableAt: deferTime,
	}
	if err := repoA.CompleteRefund(refundID, "processor-refund-reference", completionJournal, completionEvent, deferTime); err != nil {
		t.Fatalf("first refund completion: %v", err)
	}
	// A second process finalizing the same processor result must be a no-op,
	// even though it constructed a fresh journal and outbox event.
	if err := repoB.CompleteRefund(refundID, "processor-refund-reference", domain.LedgerJournalEntry{}, domain.OutboxEvent{}, deferTime.Add(time.Second)); err != nil {
		t.Fatalf("same-reference refund completion should be idempotent: %v", err)
	}
	if err := repoB.CompleteRefund(refundID, "different-processor-reference", domain.LedgerJournalEntry{}, domain.OutboxEvent{}, deferTime.Add(2*time.Second)); err != ErrConflict {
		t.Fatalf("different-reference completion error=%v, want ErrConflict", err)
	}

	storedRefund, err := repoA.GetRefund(refundID)
	if err != nil {
		t.Fatal(err)
	}
	if storedRefund.Status != domain.RefundSucceeded || storedRefund.ProcessorReference != "processor-refund-reference" {
		t.Fatalf("unexpected final refund state: %#v", storedRefund)
	}
	storedIntent, err := repoA.GetPaymentIntent(intentID)
	if err != nil {
		t.Fatal(err)
	}
	if storedIntent.AmountRefunded != 10000 || storedIntent.AmountRefundPending != 0 {
		t.Fatalf("unexpected final refund totals: refunded=%d pending=%d", storedIntent.AmountRefunded, storedIntent.AmountRefundPending)
	}
	var completionJournals, completionEvents int
	if err := repoA.db.QueryRow(`SELECT COUNT(*) FROM ledger_journal_entries WHERE reference_type='refund_succeeded' AND reference_id=$1`, refundID).Scan(&completionJournals); err != nil {
		t.Fatal(err)
	}
	if err := repoA.db.QueryRow(`SELECT COUNT(*) FROM outbox_events WHERE aggregate_id=$1 AND event_type='refund.updated'`, refundID).Scan(&completionEvents); err != nil {
		t.Fatal(err)
	}
	if completionJournals != 1 || completionEvents != 1 {
		t.Fatalf("completion journal/event counts = %d/%d, want 1/1", completionJournals, completionEvents)
	}
}
