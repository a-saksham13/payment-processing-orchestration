package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/example/payrail/internal/domain"
	"github.com/example/payrail/internal/processor"
	"github.com/example/payrail/internal/store"
)

func newCapturedPayment(t *testing.T) (*store.MemoryRepository, *PaymentService, *FinancialService, domain.PaymentIntent) {
	t.Helper()
	repo := store.NewMemoryRepository()
	proc := processor.NewSimulatedProcessor()
	payments := NewPaymentService(repo, proc, 290)
	financials := NewFinancialService(repo, proc)
	method, err := payments.CreatePaymentMethod("cus_finance", domain.PaymentMethodCard, domain.ScenarioSuccess)
	if err != nil {
		t.Fatalf("CreatePaymentMethod: %v", err)
	}
	intent, err := payments.CreatePaymentIntent(49900, "inr", "cus_finance", domain.CaptureAutomatic, domain.ConfirmationAutomatic)
	if err != nil {
		t.Fatalf("CreatePaymentIntent: %v", err)
	}
	intent, err = payments.Confirm(context.Background(), intent.ID, method.ID)
	if err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	if intent.Status != domain.StatusSucceeded {
		t.Fatalf("status=%q, want succeeded", intent.Status)
	}
	return repo, payments, financials, intent
}

func assertBalanced(t *testing.T, journal domain.LedgerJournalEntry) {
	t.Helper()
	if err := journal.Validate(); err != nil {
		t.Fatalf("journal %s is not balanced: %v", journal.ID, err)
	}
}

func TestCaptureCreatesLedgerJournalAndPendingMerchantBalance(t *testing.T) {
	repo, _, financials, intent := newCapturedPayment(t)
	capture, err := repo.GetCaptureByPaymentIntent(intent.ID)
	if err != nil {
		t.Fatalf("GetCaptureByPaymentIntent: %v", err)
	}
	if capture.Amount != 49900 || capture.FeeAmount != 1447 || capture.NetAmount != 48453 {
		t.Fatalf("unexpected capture accounting: %#v", capture)
	}
	balance, err := financials.GetBalance(domain.DemoMerchantID, "inr")
	if err != nil {
		t.Fatal(err)
	}
	if balance.Pending != 48453 || balance.Available != 0 {
		t.Fatalf("unexpected balance after capture: %#v", balance)
	}
	journals, err := financials.ListLedgerEntries(domain.DemoMerchantID, "INR", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(journals) != 1 || journals[0].ReferenceType != "capture" {
		t.Fatalf("unexpected journals: %#v", journals)
	}
	assertBalanced(t, journals[0])
	var debit, credit int64
	for _, line := range journals[0].Lines {
		debit += line.Debit
		credit += line.Credit
	}
	if debit != 49900 || credit != 49900 {
		t.Fatalf("journal totals debit=%d credit=%d", debit, credit)
	}
}

func TestPartialRefundReservesAndThenConsumesMerchantFunds(t *testing.T) {
	repo, _, financials, intent := newCapturedPayment(t)
	refund, err := financials.CreateRefund(context.Background(), intent.ID, 10000, "requested_by_customer")
	if err != nil {
		t.Fatalf("CreateRefund: %v", err)
	}
	if refund.Status != domain.RefundSucceeded {
		t.Fatalf("refund status=%q", refund.Status)
	}
	if refund.Amount != 10000 || refund.ProcessorReference == "" {
		t.Fatalf("unexpected refund: %#v", refund)
	}
	updatedIntent, err := repo.GetPaymentIntent(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updatedIntent.AmountRefunded != 10000 || updatedIntent.AmountRefundPending != 0 {
		t.Fatalf("unexpected refund totals: refunded=%d pending=%d", updatedIntent.AmountRefunded, updatedIntent.AmountRefundPending)
	}
	balance, err := financials.GetBalance(domain.DemoMerchantID, "INR")
	if err != nil {
		t.Fatal(err)
	}
	if balance.Pending != 38453 || balance.RefundsPending != 0 {
		t.Fatalf("unexpected balance after refund: %#v", balance)
	}
	journals, err := financials.ListLedgerEntries(domain.DemoMerchantID, "INR", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(journals) != 3 {
		t.Fatalf("got %d journals, want capture + reservation + completion", len(journals))
	}
	for _, journal := range journals {
		assertBalanced(t, journal)
	}
	if _, err := financials.CreateRefund(context.Background(), intent.ID, 40000, "requested_by_customer"); err == nil {
		t.Fatal("expected an over-refund to be rejected")
	}
}

func TestRefundFinalizationIsIdempotentForSameProcessorResult(t *testing.T) {
	repo, _, financials, intent := newCapturedPayment(t)
	beforeIntent, err := repo.GetPaymentIntent(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	refund, err := financials.CreateRefund(context.Background(), intent.ID, 10000, "requested_by_customer")
	if err != nil {
		t.Fatal(err)
	}
	if refund.Status != domain.RefundSucceeded || refund.ProcessorReference == "" {
		t.Fatalf("unexpected refund: %#v", refund)
	}

	before, err := repo.ListLedgerJournalEntries(domain.DemoMerchantID, "INR", 100)
	if err != nil {
		t.Fatal(err)
	}
	// The second finalizer represents an API/worker race after the first path
	// has committed. Its newly generated journal/event must not be appended.
	if err := repo.CompleteRefund(refund.ID, refund.ProcessorReference, domain.LedgerJournalEntry{}, domain.OutboxEvent{}, refund.UpdatedAt.Add(time.Second)); err != nil {
		t.Fatalf("same processor result should be an idempotent success: %v", err)
	}
	if err := repo.CompleteRefund(refund.ID, "different-processor-reference", domain.LedgerJournalEntry{}, domain.OutboxEvent{}, refund.UpdatedAt.Add(2*time.Second)); err != store.ErrConflict {
		t.Fatalf("different processor result error=%v, want ErrConflict", err)
	}
	after, err := repo.ListLedgerJournalEntries(domain.DemoMerchantID, "INR", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("idempotent completion changed ledger journal count from %d to %d", len(before), len(after))
	}
	afterIntent, err := repo.GetPaymentIntent(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterIntent.Version != beforeIntent.Version+2 {
		t.Fatalf("PaymentIntent version=%d, want %d (one reservation and one completion)", afterIntent.Version, beforeIntent.Version+2)
	}
}

func TestRefundReservationUsesPendingBeforeAvailable(t *testing.T) {
	_, _, financials, intent := newCapturedPayment(t)
	batch, err := financials.CreateSettlementBatch(domain.DemoMerchantID, "INR")
	if err != nil {
		t.Fatalf("CreateSettlementBatch: %v", err)
	}
	if batch.Amount != 48453 || batch.CaptureCount != 1 {
		t.Fatalf("unexpected batch: %#v", batch)
	}
	refund, err := financials.CreateRefund(context.Background(), intent.ID, 12000, "duplicate")
	if err != nil {
		t.Fatal(err)
	}
	if refund.Status != domain.RefundSucceeded {
		t.Fatalf("status=%q", refund.Status)
	}
	balance, err := financials.GetBalance(domain.DemoMerchantID, "INR")
	if err != nil {
		t.Fatal(err)
	}
	if balance.Pending != 0 || balance.Available != 36453 || balance.RefundsPending != 0 {
		t.Fatalf("unexpected post-settlement refund balance: %#v", balance)
	}
}

func TestSettlementAndPayoutLifecycle(t *testing.T) {
	_, _, financials, _ := newCapturedPayment(t)
	batch, err := financials.CreateSettlementBatch("", "inr")
	if err != nil {
		t.Fatalf("CreateSettlementBatch: %v", err)
	}
	balance, err := financials.GetBalance("", "inr")
	if err != nil {
		t.Fatal(err)
	}
	if balance.Pending != 0 || balance.Available != 48453 {
		t.Fatalf("unexpected settled balance: %#v", balance)
	}

	payout, err := financials.CreatePayout("", "INR", 20000, "bank_demo")
	if err != nil {
		t.Fatalf("CreatePayout: %v", err)
	}
	balance, _ = financials.GetBalance("", "INR")
	if balance.Available != 28453 || balance.InTransit != 20000 {
		t.Fatalf("unexpected pending payout balance: %#v", balance)
	}
	paid, err := financials.MarkPayoutPaid(payout.ID)
	if err != nil {
		t.Fatalf("MarkPayoutPaid: %v", err)
	}
	if paid.Status != domain.PayoutPaid || paid.ProcessorReference == "" {
		t.Fatalf("unexpected payout: %#v", paid)
	}
	balance, _ = financials.GetBalance("", "INR")
	if balance.Available != 28453 || balance.InTransit != 0 {
		t.Fatalf("unexpected paid payout balance: %#v", balance)
	}
	if _, err := financials.GetSettlementBatch(batch.ID); err != nil {
		t.Fatalf("GetSettlementBatch: %v", err)
	}
	journals, err := financials.ListLedgerEntries("", "INR", 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, journal := range journals {
		assertBalanced(t, journal)
	}
}

func TestConcurrentRefundsCannotExceedCapturedAmount(t *testing.T) {
	_, _, financials, intent := newCapturedPayment(t)
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := financials.CreateRefund(context.Background(), intent.ID, 30000, "requested_by_customer")
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	succeeded := 0
	for err := range results {
		if err == nil {
			succeeded++
		}
	}
	if succeeded != 1 {
		t.Fatalf("successful refunds=%d, want exactly 1", succeeded)
	}
}

func TestRefundCanBeFullWhenAmountOmitted(t *testing.T) {
	repo, _, financials, intent := newCapturedPayment(t)
	refund, err := financials.CreateRefund(context.Background(), intent.ID, 0, "requested_by_customer")
	if err != nil {
		t.Fatal(err)
	}
	if refund.Amount != 49900 {
		t.Fatalf("full refund amount=%d, want 49900", refund.Amount)
	}
	updated, _ := repo.GetPaymentIntent(intent.ID)
	if updated.AmountRefunded != 49900 {
		t.Fatalf("amount_refunded=%d", updated.AmountRefunded)
	}
}

func TestUnknownRefundOutcomeKeepsFundsReserved(t *testing.T) {
	repo, _, financials, intent := newCapturedPayment(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	refund, err := financials.CreateRefund(ctx, intent.ID, 10000, "requested_by_customer")
	if err != nil {
		t.Fatalf("CreateRefund should preserve an unknown outcome as pending: %v", err)
	}
	if refund.Status != domain.RefundPending {
		t.Fatalf("refund status=%q, want pending", refund.Status)
	}
	updated, err := repo.GetPaymentIntent(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.AmountRefundPending != 10000 || updated.AmountRefunded != 0 {
		t.Fatalf("unexpected PaymentIntent refund totals: pending=%d refunded=%d", updated.AmountRefundPending, updated.AmountRefunded)
	}
	balance, err := financials.GetBalance(domain.DemoMerchantID, "INR")
	if err != nil {
		t.Fatal(err)
	}
	if balance.Pending != 38453 || balance.RefundsPending != 10000 {
		t.Fatalf("unexpected balance while refund outcome is unknown: %#v", balance)
	}
}

func TestSettlementRejectsStaleBalanceAndCaptureSnapshot(t *testing.T) {
	repo, payments, _, firstIntent := newCapturedPayment(t)
	initialBalance, err := repo.GetBalance(domain.DemoMerchantID, "INR")
	if err != nil {
		t.Fatal(err)
	}
	initialCaptures, err := repo.ListUnsettledCaptures(domain.DemoMerchantID, "INR")
	if err != nil {
		t.Fatal(err)
	}
	if len(initialCaptures) != 1 {
		t.Fatalf("initial unsettled captures=%d, want 1", len(initialCaptures))
	}

	secondMethod, err := payments.CreatePaymentMethod("cus_finance_2", domain.PaymentMethodCard, domain.ScenarioSuccess)
	if err != nil {
		t.Fatal(err)
	}
	secondIntent, err := payments.CreatePaymentIntent(20000, "INR", "cus_finance_2", domain.CaptureAutomatic, domain.ConfirmationAutomatic)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := payments.Confirm(context.Background(), secondIntent.ID, secondMethod.ID); err != nil {
		t.Fatal(err)
	}

	batch := domain.SettlementBatch{
		ID: "sb_stale", MerchantID: domain.DemoMerchantID, Currency: "INR",
		Amount: initialBalance.Pending, CaptureCount: len(initialCaptures), Status: "completed",
	}
	journal := domain.LedgerJournalEntry{
		ID: "je_stale", MerchantID: domain.DemoMerchantID,
		ReferenceType: "settlement_batch", ReferenceID: batch.ID, Currency: "INR",
		Lines: []domain.LedgerLine{
			{AccountCode: domain.AccountMerchantPending, OwnerID: domain.DemoMerchantID, Debit: batch.Amount},
			{AccountCode: domain.AccountMerchantAvailable, OwnerID: domain.DemoMerchantID, Credit: batch.Amount},
		},
	}
	ids := []string{initialCaptures[0].ID}
	if err := repo.CreateSettlementBatch(batch, journal, ids); err == nil {
		t.Fatal("expected stale settlement snapshot to be rejected")
	}

	if _, err := repo.GetSettlementBatch(batch.ID); err == nil {
		t.Fatal("stale settlement batch must not have been persisted")
	}
	if _, err := repo.GetPaymentIntent(firstIntent.ID); err != nil {
		t.Fatal(err)
	}
}

func TestManualPartialCaptureRecordsCapturedAmountAndFee(t *testing.T) {
	repo := store.NewMemoryRepository()
	proc := processor.NewSimulatedProcessor()
	payments := NewPaymentService(repo, proc, 290)
	method, err := payments.CreatePaymentMethod("cus_manual_capture", domain.PaymentMethodCard, domain.ScenarioSuccess)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := payments.CreatePaymentIntent(49900, "INR", "cus_manual_capture", domain.CaptureManual, domain.ConfirmationAutomatic)
	if err != nil {
		t.Fatal(err)
	}
	intent, err = payments.Confirm(context.Background(), intent.ID, method.ID)
	if err != nil {
		t.Fatal(err)
	}
	if intent.Status != domain.StatusRequiresCapture || intent.AmountCapturable != 49900 || intent.AmountReceived != 0 {
		t.Fatalf("unexpected pre-capture state: %#v", intent)
	}
	intent, err = payments.Capture(context.Background(), intent.ID, 42000)
	if err != nil {
		t.Fatal(err)
	}
	if intent.Status != domain.StatusSucceeded || intent.AmountReceived != 42000 || intent.AmountCapturable != 0 {
		t.Fatalf("unexpected post-capture state: %#v", intent)
	}
	capture, err := repo.GetCaptureByPaymentIntent(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if capture.Amount != 42000 || capture.FeeAmount != 1218 || capture.NetAmount != 40782 {
		t.Fatalf("unexpected partial capture record: %#v", capture)
	}
	balance, err := repo.GetBalance(domain.DemoMerchantID, "INR")
	if err != nil {
		t.Fatal(err)
	}
	if balance.Pending != 40782 {
		t.Fatalf("pending=%d, want 40782", balance.Pending)
	}
}

func TestFullRefundCanCreateMerchantNegativeAvailableBalance(t *testing.T) {
	_, _, financials, intent := newCapturedPayment(t)
	refund, err := financials.CreateRefund(context.Background(), intent.ID, 0, "requested_by_customer")
	if err != nil {
		t.Fatal(err)
	}
	if refund.Amount != 49900 || refund.Status != domain.RefundSucceeded {
		t.Fatalf("unexpected full refund: %#v", refund)
	}
	balance, err := financials.GetBalance(domain.DemoMerchantID, "INR")
	if err != nil {
		t.Fatal(err)
	}
	if balance.Pending != 0 || balance.Available != -1447 || balance.RefundsPending != 0 {
		t.Fatalf("unexpected balance after full refund: %#v", balance)
	}
}

func TestConcurrentRefundsAcrossFinancialServiceInstancesRemainBounded(t *testing.T) {
	repo, _, _, intent := newCapturedPayment(t)
	proc := processor.NewSimulatedProcessor()
	// The PaymentIntent/capture were created by an earlier processor instance;
	// refund execution itself is shared by both financial service instances.
	shared := &barrierPaymentRepository{
		Repository: repo,
		targetID:   intent.ID,
		release:    make(chan struct{}),
	}
	serviceA := NewFinancialService(shared, proc)
	serviceB := NewFinancialService(shared, proc)

	results := make(chan error, 2)
	start := make(chan struct{})
	for _, svc := range []*FinancialService{serviceA, serviceB} {
		go func(svc *FinancialService) {
			<-start
			_, err := svc.CreateRefund(context.Background(), intent.ID, 30000, "requested_by_customer")
			results <- err
		}(svc)
	}
	close(start)

	succeeded := 0
	failed := 0
	for i := 0; i < 2; i++ {
		if err := <-results; err == nil {
			succeeded++
		} else {
			failed++
		}
	}
	if succeeded != 1 || failed != 1 {
		t.Fatalf("succeeded=%d failed=%d, want one success and one rejection", succeeded, failed)
	}

	stored, err := repo.GetPaymentIntent(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.AmountRefunded+stored.AmountRefundPending > stored.AmountReceived {
		t.Fatalf("refund totals exceeded captured amount: refunded=%d pending=%d received=%d", stored.AmountRefunded, stored.AmountRefundPending, stored.AmountReceived)
	}
}
