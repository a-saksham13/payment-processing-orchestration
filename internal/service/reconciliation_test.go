package service

import (
	"context"
	"testing"
	"time"

	"github.com/example/payrail/internal/domain"
	"github.com/example/payrail/internal/processor"
	"github.com/example/payrail/internal/store"
)

func TestReconcileAmbiguousAuthorizationToCapturedPayment(t *testing.T) {
	repo := store.NewMemoryRepository()
	proc := processor.NewSimulatedProcessor()
	payments := NewPaymentService(repo, proc, 290)
	financial := NewFinancialService(repo, proc)
	reconciler := NewReconciliationService(repo, payments, financial)

	intent, method := createIntentAndMethod(t, payments, domain.CaptureAutomatic, domain.ConfirmationAutomatic, domain.ScenarioAmbiguous)
	pending, err := payments.Confirm(context.Background(), intent.ID, method.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pending.Status != domain.StatusProcessing {
		t.Fatalf("status=%s, want processing", pending.Status)
	}

	stats, err := reconciler.ReconcileOnce(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if stats.PaymentsChecked != 1 || stats.PaymentsResolved != 1 {
		t.Fatalf("unexpected reconciliation stats: %#v", stats)
	}
	resolved, err := payments.GetPaymentIntent(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Status != domain.StatusSucceeded || resolved.AmountReceived != intent.Amount {
		t.Fatalf("payment was not reconciled to success: %#v", resolved)
	}
	capture, err := financial.GetCapture(intent.ID)
	if err != nil || capture.Amount != intent.Amount {
		t.Fatalf("capture missing after reconciliation: %#v, %v", capture, err)
	}
}

func TestReconcileAuthorizationResponseLostAfterProcessorSuccess(t *testing.T) {
	repo := store.NewMemoryRepository()
	proc := processor.NewSimulatedProcessor()
	if err := proc.InjectPostSuccessFailure("authorize", 1); err != nil {
		t.Fatal(err)
	}
	payments := NewPaymentService(repo, proc)
	financial := NewFinancialService(repo, proc)
	reconciler := NewReconciliationService(repo, payments, financial)

	intent, method := createIntentAndMethod(t, payments, domain.CaptureAutomatic, domain.ConfirmationAutomatic, domain.ScenarioSuccess)
	pending, err := payments.Confirm(context.Background(), intent.ID, method.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pending.Status != domain.StatusProcessing {
		t.Fatalf("status=%s, want processing", pending.Status)
	}

	stats, err := reconciler.ReconcileOnce(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if stats.PaymentsResolved != 1 {
		t.Fatalf("resolved=%d, want 1", stats.PaymentsResolved)
	}
	resolved, _ := payments.GetPaymentIntent(intent.ID)
	if resolved.Status != domain.StatusSucceeded {
		t.Fatalf("status=%s, want succeeded", resolved.Status)
	}
}

func TestReconcileCaptureResponseLostAfterProcessorSuccess(t *testing.T) {
	repo := store.NewMemoryRepository()
	proc := processor.NewSimulatedProcessor()
	payments := NewPaymentService(repo, proc)
	financial := NewFinancialService(repo, proc)
	reconciler := NewReconciliationService(repo, payments, financial)

	intent, method := createIntentAndMethod(t, payments, domain.CaptureManual, domain.ConfirmationAutomatic, domain.ScenarioSuccess)
	if _, err := payments.Confirm(context.Background(), intent.ID, method.ID); err != nil {
		t.Fatal(err)
	}
	if err := proc.InjectPostSuccessFailure("capture", 1); err != nil {
		t.Fatal(err)
	}
	pending, err := payments.Capture(context.Background(), intent.ID, 42000)
	if err != nil {
		t.Fatal(err)
	}
	if pending.Status != domain.StatusProcessing {
		t.Fatalf("status=%s, want processing", pending.Status)
	}

	stats, err := reconciler.ReconcileOnce(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if stats.PaymentsResolved != 1 {
		t.Fatalf("resolved=%d, want 1", stats.PaymentsResolved)
	}
	resolved, _ := payments.GetPaymentIntent(intent.ID)
	if resolved.Status != domain.StatusSucceeded || resolved.AmountReceived != 42000 {
		t.Fatalf("unexpected reconciled payment: %#v", resolved)
	}
}

func TestReconcileRefundResponseLostAfterProcessorSuccess(t *testing.T) {
	repo := store.NewMemoryRepository()
	proc := processor.NewSimulatedProcessor()
	payments := NewPaymentService(repo, proc)
	financial := NewFinancialService(repo, proc)
	reconciler := NewReconciliationService(repo, payments, financial)

	intent, method := createIntentAndMethod(t, payments, domain.CaptureAutomatic, domain.ConfirmationAutomatic, domain.ScenarioSuccess)
	if _, err := payments.Confirm(context.Background(), intent.ID, method.ID); err != nil {
		t.Fatal(err)
	}
	if err := proc.InjectPostSuccessFailure("refund", 1); err != nil {
		t.Fatal(err)
	}
	refund, err := financial.CreateRefund(context.Background(), intent.ID, 10000, "requested_by_customer")
	if err != nil {
		t.Fatal(err)
	}
	if refund.Status != domain.RefundPending {
		t.Fatalf("refund status=%s, want pending", refund.Status)
	}

	stats, err := reconciler.ReconcileOnce(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if stats.RefundsChecked != 1 || stats.RefundsResolved != 1 {
		t.Fatalf("unexpected reconciliation stats: %#v", stats)
	}
	resolved, err := financial.GetRefund(refund.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Status != domain.RefundSucceeded {
		t.Fatalf("refund status=%s, want succeeded", resolved.Status)
	}
	balance, err := financial.GetBalance(domain.DemoMerchantID, "INR")
	if err != nil {
		t.Fatal(err)
	}
	if balance.RefundsPending != 0 {
		t.Fatalf("refund payable balance=%d, want 0", balance.RefundsPending)
	}
}

func TestReconciliationReplaysAuthorizationWhenProcessorHasNoRecord(t *testing.T) {
	repo := store.NewMemoryRepository()
	proc := processor.NewSimulatedProcessor()
	payments := NewPaymentService(repo, proc)
	financial := NewFinancialService(repo, proc)
	reconciler := NewReconciliationService(repo, payments, financial)
	intent, method := createIntentAndMethod(t, payments, domain.CaptureAutomatic, domain.ConfirmationAutomatic, domain.ScenarioSuccess)

	// Simulate a process crash after the durable operation record is written,
	// but before the first authorization request reaches the processor.
	attempt := domain.PaymentAttempt{
		ID: "pat_crash_before_authorize", PaymentIntentID: intent.ID,
		PaymentMethodID: method.ID, AttemptNumber: 1, Status: domain.AttemptPending,
		CreatedAt: intent.CreatedAt, UpdatedAt: intent.UpdatedAt,
	}
	intent.ActiveAttemptID = attempt.ID
	intent.PaymentMethodID = method.ID
	intent.Status = domain.StatusProcessing
	if err := repo.SavePaymentState(intent, &attempt, nil); err != nil {
		t.Fatal(err)
	}

	stats, err := reconciler.ReconcileOnce(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if stats.PaymentsChecked != 1 || stats.PaymentsResolved != 1 {
		t.Fatalf("expected the missing authorization to be safely replayed: %#v", stats)
	}
	resolved, err := payments.GetPaymentIntent(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Status != domain.StatusSucceeded {
		t.Fatalf("status=%s, want succeeded", resolved.Status)
	}
}

func TestReconciliationReplaysCaptureWhenProcessorHasNoRecord(t *testing.T) {
	repo := store.NewMemoryRepository()
	proc := processor.NewSimulatedProcessor()
	payments := NewPaymentService(repo, proc)
	financial := NewFinancialService(repo, proc)
	reconciler := NewReconciliationService(repo, payments, financial)
	intent, method := createIntentAndMethod(t, payments, domain.CaptureManual, domain.ConfirmationAutomatic, domain.ScenarioSuccess)
	if _, err := payments.Confirm(context.Background(), intent.ID, method.ID); err != nil {
		t.Fatal(err)
	}

	// Persist the capture operation before simulating a crash before the
	// processor receives it. Reconciliation must replay the exact amount.
	processing, err := payments.GetPaymentIntent(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	attempts, err := repo.ListAttempts(intent.ID)
	if err != nil || len(attempts) != 1 {
		t.Fatalf("attempt lookup failed: %v; attempts=%d", err, len(attempts))
	}
	attempt := attempts[0]
	processing.Status = domain.StatusProcessing
	processing.PendingCaptureAmount = 42000
	attempt.Status = domain.AttemptAuthorized
	if err := repo.SavePaymentState(processing, &attempt, nil); err != nil {
		t.Fatal(err)
	}

	stats, err := reconciler.ReconcileOnce(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if stats.PaymentsResolved != 1 {
		t.Fatalf("expected missing capture to be replayed: %#v", stats)
	}
	resolved, err := payments.GetPaymentIntent(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Status != domain.StatusSucceeded || resolved.AmountReceived != 42000 {
		t.Fatalf("unexpected recovered payment: %#v", resolved)
	}
}

func TestReconciliationReplaysRefundWhenProcessorHasNoRecord(t *testing.T) {
	repo := store.NewMemoryRepository()
	proc := processor.NewSimulatedProcessor()
	payments := NewPaymentService(repo, proc)
	financial := NewFinancialService(repo, proc)
	intent, method := createIntentAndMethod(t, payments, domain.CaptureAutomatic, domain.ConfirmationAutomatic, domain.ScenarioSuccess)
	if _, err := payments.Confirm(context.Background(), intent.ID, method.ID); err != nil {
		t.Fatal(err)
	}
	capture, err := financial.GetCapture(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	balance, err := financial.GetBalance(domain.DemoMerchantID, "INR")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	refund := domain.Refund{
		ID: "re_crash_before_processor_refund", PaymentIntentID: intent.ID,
		CaptureID: capture.ID, MerchantID: domain.DemoMerchantID,
		Amount: 10000, Currency: "INR", Status: domain.RefundPending,
		PendingReserved: min64(max64(balance.Pending, 0), 10000),
		CreatedAt:       now, UpdatedAt: now,
	}
	refund.AvailableReserved = refund.Amount - refund.PendingReserved
	journal := domain.LedgerJournalEntry{
		ID: newID("je"), MerchantID: refund.MerchantID,
		ReferenceType: "refund_reserved", ReferenceID: refund.ID,
		Currency: refund.Currency, Description: "Reserve funds before processor request",
		CreatedAt: now, Lines: refundReservationLines(refund),
	}
	event := financial.newFinancialEvent("refund.created", refund.ID, refund, now)
	if err := repo.ReserveRefund(refund, journal, event); err != nil {
		t.Fatal(err)
	}

	resolved, err := financial.ReconcilePendingRefund(context.Background(), refund.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !resolved {
		t.Fatal("expected pending refund to be replayed and resolved")
	}
	stored, err := financial.GetRefund(refund.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != domain.RefundSucceeded {
		t.Fatalf("refund status=%s, want succeeded", stored.Status)
	}
}

func TestReconciliationCanResolveAuthorizationAndCaptureInSeparatePasses(t *testing.T) {
	repo := store.NewMemoryRepository()
	proc := processor.NewSimulatedProcessor()
	if err := proc.InjectPostSuccessFailure("authorize", 1); err != nil {
		t.Fatal(err)
	}
	if err := proc.InjectPostSuccessFailure("capture", 1); err != nil {
		t.Fatal(err)
	}
	payments := NewPaymentService(repo, proc)
	financial := NewFinancialService(repo, proc)
	reconciler := NewReconciliationService(repo, payments, financial)

	intent, method := createIntentAndMethod(t, payments, domain.CaptureAutomatic, domain.ConfirmationAutomatic, domain.ScenarioSuccess)
	pending, err := payments.Confirm(context.Background(), intent.ID, method.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pending.Status != domain.StatusProcessing {
		t.Fatalf("status=%s, want processing", pending.Status)
	}

	first, err := reconciler.ReconcileOnce(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if first.PaymentsChecked != 1 || first.PaymentsResolved != 0 {
		t.Fatalf("first pass must not count an unresolved capture as resolved: %#v", first)
	}
	stillProcessing, _ := payments.GetPaymentIntent(intent.ID)
	if stillProcessing.Status != domain.StatusProcessing {
		t.Fatalf("status=%s, want processing", stillProcessing.Status)
	}
	// The first unresolved pass schedules a five-second retry. Move the
	// persisted eligibility time forward in the test rather than sleeping.
	stillProcessing.ReconcileAfter = time.Now().UTC().Add(-time.Second)
	if err := repo.SavePaymentIntent(stillProcessing); err != nil {
		t.Fatal(err)
	}

	second, err := reconciler.ReconcileOnce(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if second.PaymentsChecked != 1 || second.PaymentsResolved != 1 {
		t.Fatalf("second pass should resolve the capture: %#v", second)
	}
	resolved, _ := payments.GetPaymentIntent(intent.ID)
	if resolved.Status != domain.StatusSucceeded {
		t.Fatalf("status=%s, want succeeded", resolved.Status)
	}
}

func TestConcurrentReconciliationAcrossServiceInstancesCreatesOneCapture(t *testing.T) {
	repo := store.NewMemoryRepository()
	proc := processor.NewSimulatedProcessor()
	creator := NewPaymentService(repo, proc)
	intent, method := createIntentAndMethod(t, creator, domain.CaptureAutomatic, domain.ConfirmationAutomatic, domain.ScenarioAmbiguous)
	pending, err := creator.Confirm(context.Background(), intent.ID, method.ID)
	if err != nil || pending.Status != domain.StatusProcessing {
		t.Fatalf("setup confirmation = status %q, error %v", pending.Status, err)
	}

	shared := &barrierPaymentRepository{
		Repository: repo,
		targetID:   intent.ID,
		release:    make(chan struct{}),
	}
	serviceA := NewPaymentService(shared, proc)
	serviceB := NewPaymentService(shared, proc)
	type result struct {
		resolved bool
		err      error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for _, svc := range []*PaymentService{serviceA, serviceB} {
		go func(svc *PaymentService) {
			<-start
			resolved, err := svc.ReconcileProcessingIntent(context.Background(), intent.ID)
			results <- result{resolved: resolved, err: err}
		}(svc)
	}
	close(start)

	completed := 0
	conflicted := 0
	for i := 0; i < 2; i++ {
		got := <-results
		if got.err == nil && got.resolved {
			completed++
		} else if got.err != nil {
			conflicted++
		}
	}
	if completed != 1 || conflicted != 1 {
		t.Fatalf("completed=%d conflicted=%d, want exactly one winner", completed, conflicted)
	}

	financial := NewFinancialService(repo, proc)
	stored, err := creator.GetPaymentIntent(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != domain.StatusSucceeded || stored.AmountReceived != intent.Amount {
		t.Fatalf("unexpected final payment: status=%s received=%d", stored.Status, stored.AmountReceived)
	}
	if _, err := financial.GetCapture(intent.ID); err != nil {
		t.Fatalf("capture should be committed exactly once: %v", err)
	}
	journals, err := financial.ListLedgerEntries(domain.DemoMerchantID, "INR", 20)
	if err != nil {
		t.Fatal(err)
	}
	captureJournals := 0
	for _, journal := range journals {
		if journal.ReferenceType == "capture" && journal.ReferenceID != "" {
			captureJournals++
		}
	}
	if captureJournals != 1 {
		t.Fatalf("capture journal count=%d, want 1", captureJournals)
	}
}

func TestReconciliationSkipsProcessingOperationUntilEligible(t *testing.T) {
	repo := store.NewMemoryRepository()
	proc := processor.NewSimulatedProcessor()
	payments := NewPaymentService(repo, proc)
	financial := NewFinancialService(repo, proc)
	reconciler := NewReconciliationService(repo, payments, financial)
	intent, method := createIntentAndMethod(t, payments, domain.CaptureAutomatic, domain.ConfirmationAutomatic, domain.ScenarioAmbiguous)
	pending, err := payments.Confirm(context.Background(), intent.ID, method.ID)
	if err != nil || pending.Status != domain.StatusProcessing {
		t.Fatalf("setup confirmation = status %q, error %v", pending.Status, err)
	}

	future := time.Now().UTC().Add(time.Minute)
	pending.ReconcileAfter = future
	if err := repo.SavePaymentIntent(pending); err != nil {
		t.Fatal(err)
	}
	pending, err = payments.GetPaymentIntent(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	stats, err := reconciler.ReconcileOnce(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if stats.PaymentsChecked != 0 {
		t.Fatalf("checked %d payments before reconcile_after", stats.PaymentsChecked)
	}

	pending.ReconcileAfter = time.Now().UTC().Add(-time.Second)
	if err := repo.SavePaymentIntent(pending); err != nil {
		t.Fatal(err)
	}
	stats, err = reconciler.ReconcileOnce(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if stats.PaymentsChecked != 1 || stats.PaymentsResolved != 1 {
		t.Fatalf("eligible payment was not reconciled: %#v", stats)
	}
}
