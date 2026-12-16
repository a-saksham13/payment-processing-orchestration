package service

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/example/payrail/internal/domain"
	"github.com/example/payrail/internal/processor"
	"github.com/example/payrail/internal/store"
)

const refundOperationGracePeriod = 30 * time.Second

type FinancialService struct {
	repo      store.Repository
	processor processor.PaymentProcessor
	now       func() time.Time
}

func NewFinancialService(repo store.Repository, paymentProcessor processor.PaymentProcessor) *FinancialService {
	return &FinancialService{repo: repo, processor: paymentProcessor, now: time.Now}
}

func (s *FinancialService) CreateRefund(ctx context.Context, paymentIntentID string, amount int64, reason string) (domain.Refund, error) {
	intent, err := s.repo.GetPaymentIntent(paymentIntentID)
	if err != nil {
		return domain.Refund{}, MapStoreError(err, "payment intent")
	}
	if intent.Status != domain.StatusSucceeded || intent.AmountReceived <= 0 {
		return domain.Refund{}, Conflict("only a successfully captured payment can be refunded")
	}
	remaining := intent.AmountReceived - intent.AmountRefunded - intent.AmountRefundPending
	if amount == 0 {
		amount = remaining // An omitted amount means refund the remaining captured amount.
	}
	if amount <= 0 || amount > remaining {
		return domain.Refund{}, BadRequest("amount must be positive and no greater than the unrefunded captured amount")
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "requested_by_customer"
	}
	switch reason {
	case "requested_by_customer", "duplicate", "fraudulent":
	default:
		return domain.Refund{}, BadRequest("reason must be requested_by_customer, duplicate, or fraudulent")
	}
	capture, err := s.repo.GetCaptureByPaymentIntent(intent.ID)
	if err != nil {
		return domain.Refund{}, Internal("captured payment record is missing")
	}
	balance, err := s.repo.GetBalance(intent.MerchantID, intent.Currency)
	if err != nil {
		return domain.Refund{}, Internal("could not read merchant balance")
	}
	pendingReserved := min64(max64(balance.Pending, 0), amount)
	availableReserved := amount - pendingReserved
	now := s.now().UTC()
	refund := domain.Refund{
		ID: newID("re"), PaymentIntentID: intent.ID, CaptureID: capture.ID,
		MerchantID: intent.MerchantID, Amount: amount, Currency: intent.Currency,
		Status: domain.RefundPending, Reason: reason,
		PendingReserved: pendingReserved, AvailableReserved: availableReserved,
		// A pending reservation is durable before the processor call begins.
		// Give the API operation time to finish before a background worker is
		// allowed to recover it. Ambiguous outcomes are made eligible as soon
		// as the API call returns below.
		ReconcileAfter: now.Add(refundOperationGracePeriod),
		CreatedAt:      now, UpdatedAt: now,
	}
	reserveJournal := domain.LedgerJournalEntry{
		ID: newID("je"), MerchantID: intent.MerchantID,
		ReferenceType: "refund_reserved", ReferenceID: refund.ID,
		Currency: intent.Currency, Description: "Reserve merchant funds for refund",
		CreatedAt: now,
		Lines:     refundReservationLines(refund),
	}
	createdEvent := s.newFinancialEvent("refund.created", refund.ID, refund, now)
	if err := s.repo.ReserveRefund(refund, reserveJournal, createdEvent); err != nil {
		return domain.Refund{}, MapStoreError(err, "refund reservation")
	}

	// The stable refund ID is also the processor idempotency key. If the
	// processor completed the refund but PayRail lost the response, a retry
	// with this same operation ID must not create another external refund.
	processorResult, processorErr := s.processor.Refund(ctx, processor.RefundRequest{
		IdempotencyKey: refund.ID, RefundID: refund.ID,
		PaymentIntentID: intent.ID, CaptureID: capture.ProcessorCaptureID,
		Amount: amount, Currency: intent.Currency,
	})
	if processorErr != nil {
		// An error can mean the outcome is unknown. Keep the reservation pending
		// rather than incorrectly releasing funds or declaring a failure.
		if scheduleErr := s.repo.MarkRefundReconciliationEligible(refund.ID, s.now().UTC()); scheduleErr != nil {
			return refund, Internal("refund outcome is unknown and reconciliation could not be scheduled")
		}
		current, readErr := s.repo.GetRefund(refund.ID)
		if readErr == nil {
			return current, nil
		}
		return refund, nil
	}

	if err := s.completeRefund(refund, processorResult); err != nil {
		// The external processor may already have completed. The pending local
		// record is intentionally retained for a future reconciliation pass.
		if scheduleErr := s.repo.MarkRefundReconciliationEligible(refund.ID, s.now().UTC()); scheduleErr != nil {
			return refund, Internal("processor refund may have completed and reconciliation could not be scheduled")
		}
		return refund, Internal("processor refund may have completed, but PayRail could not finalize its local records")
	}
	return s.repo.GetRefund(refund.ID)
}

// ReconcilePendingRefund asks the processor for the authoritative result of a
// refund whose original API call had an ambiguous outcome.
func (s *FinancialService) ReconcilePendingRefund(ctx context.Context, refundID string) (bool, error) {
	refund, err := s.repo.GetRefund(refundID)
	if err != nil {
		return false, MapStoreError(err, "refund")
	}
	if refund.Status != domain.RefundPending {
		// The API path may have completed the refund after the worker claimed
		// it. Treat an already-succeeded refund as resolved, not as an error.
		return refund.Status == domain.RefundSucceeded, nil
	}
	lookup, err := s.processor.LookupRefund(ctx, refund.ID)
	if err != nil {
		return false, Internal("could not look up processor refund")
	}
	var processorResult processor.RefundResult
	if lookup.Found {
		if lookup.Request.RefundID != refund.ID || lookup.Request.PaymentIntentID != refund.PaymentIntentID ||
			lookup.Request.Amount != refund.Amount || lookup.Request.Currency != refund.Currency {
			return false, Conflict("processor refund lookup does not match the local refund")
		}
		processorResult = lookup.Result
	} else {
		// The local reservation may have committed just before PayRail crashed,
		// without the refund request ever reaching the processor. Recover the
		// processor's capture reference from our Capture record, then re-submit
		// the refund with the stable Refund ID as its processor idempotency key.
		capture, captureErr := s.repo.GetCaptureByPaymentIntent(refund.PaymentIntentID)
		if captureErr != nil || capture.ID != refund.CaptureID {
			return false, Internal("could not load the capture for pending refund")
		}
		processorResult, err = s.processor.Refund(ctx, processor.RefundRequest{
			IdempotencyKey:  refund.ID,
			RefundID:        refund.ID,
			PaymentIntentID: refund.PaymentIntentID,
			CaptureID:       capture.ProcessorCaptureID,
			Amount:          refund.Amount,
			Currency:        refund.Currency,
		})
		if err != nil {
			return false, Internal("refund retry outcome remains unknown")
		}
	}
	if err := s.completeRefund(refund, processorResult); err != nil {
		return false, err
	}
	return true, nil
}

func (s *FinancialService) completeRefund(refund domain.Refund, processorResult processor.RefundResult) error {
	completedAt := s.now().UTC()
	completionJournal := domain.LedgerJournalEntry{
		ID: newID("je"), MerchantID: refund.MerchantID,
		ReferenceType: "refund_succeeded", ReferenceID: refund.ID,
		Currency: refund.Currency, Description: "Complete refund through simulated processor",
		CreatedAt: completedAt,
		Lines: []domain.LedgerLine{
			{AccountCode: domain.AccountMerchantRefundPayable, OwnerID: refund.MerchantID, Debit: refund.Amount},
			{AccountCode: domain.AccountProcessorClearing, OwnerID: domain.SystemOwnerID, Credit: refund.Amount},
		},
	}
	updatedRefund := refund
	updatedRefund.Status = domain.RefundSucceeded
	updatedRefund.ProcessorReference = processorResult.ProcessorReference
	updatedRefund.UpdatedAt = completedAt
	updatedEvent := s.newFinancialEvent("refund.updated", refund.ID, updatedRefund, completedAt)
	return s.repo.CompleteRefund(refund.ID, processorResult.ProcessorReference, completionJournal, updatedEvent, completedAt)
}

func refundReservationLines(refund domain.Refund) []domain.LedgerLine {
	lines := make([]domain.LedgerLine, 0, 3)
	if refund.PendingReserved > 0 {
		lines = append(lines, domain.LedgerLine{AccountCode: domain.AccountMerchantPending, OwnerID: refund.MerchantID, Debit: refund.PendingReserved})
	}
	if refund.AvailableReserved > 0 {
		lines = append(lines, domain.LedgerLine{AccountCode: domain.AccountMerchantAvailable, OwnerID: refund.MerchantID, Debit: refund.AvailableReserved})
	}
	lines = append(lines, domain.LedgerLine{AccountCode: domain.AccountMerchantRefundPayable, OwnerID: refund.MerchantID, Credit: refund.Amount})
	return lines
}

func (s *FinancialService) GetRefund(id string) (domain.Refund, error) {
	refund, err := s.repo.GetRefund(id)
	if err != nil {
		return domain.Refund{}, MapStoreError(err, "refund")
	}
	return refund, nil
}

func (s *FinancialService) GetCapture(paymentIntentID string) (domain.Capture, error) {
	capture, err := s.repo.GetCaptureByPaymentIntent(paymentIntentID)
	if err != nil {
		return domain.Capture{}, MapStoreError(err, "capture")
	}
	return capture, nil
}

func (s *FinancialService) ListRefunds(paymentIntentID string, limit int) ([]domain.Refund, error) {
	refunds, err := s.repo.ListRefunds(paymentIntentID, limit)
	if err != nil {
		return nil, MapStoreError(err, "payment intent")
	}
	return refunds, nil
}

func (s *FinancialService) GetBalance(merchantID, currency string) (domain.Balance, error) {
	merchantID = normalizeMerchantID(merchantID)
	currency, err := normalizeCurrency(currency)
	if err != nil {
		return domain.Balance{}, err
	}
	return s.repo.GetBalance(merchantID, currency)
}

func (s *FinancialService) ListLedgerEntries(merchantID, currency string, limit int) ([]domain.LedgerJournalEntry, error) {
	merchantID = normalizeMerchantID(merchantID)
	currency, err := normalizeCurrency(currency)
	if err != nil {
		return nil, err
	}
	entries, err := s.repo.ListLedgerJournalEntries(merchantID, currency, limit)
	if err != nil {
		return nil, Internal("could not list ledger journal entries")
	}
	return entries, nil
}

func (s *FinancialService) CreateSettlementBatch(merchantID, currency string) (domain.SettlementBatch, error) {
	merchantID = normalizeMerchantID(merchantID)
	currency, err := normalizeCurrency(currency)
	if err != nil {
		return domain.SettlementBatch{}, err
	}
	balance, err := s.repo.GetBalance(merchantID, currency)
	if err != nil {
		return domain.SettlementBatch{}, Internal("could not read merchant balance")
	}
	if balance.Pending <= 0 {
		return domain.SettlementBatch{}, Conflict("there is no positive pending balance to settle")
	}
	captures, err := s.repo.ListUnsettledCaptures(merchantID, currency)
	if err != nil {
		return domain.SettlementBatch{}, Internal("could not list unsettled captures")
	}
	if len(captures) == 0 {
		return domain.SettlementBatch{}, Conflict("there are no unsettled captures for this balance")
	}
	now := s.now().UTC()
	batch := domain.SettlementBatch{
		ID: newID("sb"), MerchantID: merchantID, Currency: currency,
		Amount: balance.Pending, CaptureCount: len(captures), Status: "completed",
		CreatedAt: now, SettledAt: &now,
	}
	journal := domain.LedgerJournalEntry{
		ID: newID("je"), MerchantID: merchantID,
		ReferenceType: "settlement_batch", ReferenceID: batch.ID,
		Currency: currency, Description: "Move merchant funds from pending to available",
		CreatedAt: now,
		Lines: []domain.LedgerLine{
			{AccountCode: domain.AccountMerchantPending, OwnerID: merchantID, Debit: batch.Amount},
			{AccountCode: domain.AccountMerchantAvailable, OwnerID: merchantID, Credit: batch.Amount},
		},
	}
	captureIDs := make([]string, 0, len(captures))
	for _, capture := range captures {
		captureIDs = append(captureIDs, capture.ID)
	}
	if err := s.repo.CreateSettlementBatch(batch, journal, captureIDs); err != nil {
		return domain.SettlementBatch{}, MapStoreError(err, "settlement batch")
	}
	return batch, nil
}

func (s *FinancialService) GetSettlementBatch(id string) (domain.SettlementBatch, error) {
	batch, err := s.repo.GetSettlementBatch(id)
	if err != nil {
		return domain.SettlementBatch{}, MapStoreError(err, "settlement batch")
	}
	return batch, nil
}

func (s *FinancialService) CreatePayout(merchantID, currency string, amount int64, destination string) (domain.Payout, error) {
	merchantID = normalizeMerchantID(merchantID)
	currency, err := normalizeCurrency(currency)
	if err != nil {
		return domain.Payout{}, err
	}
	balance, err := s.repo.GetBalance(merchantID, currency)
	if err != nil {
		return domain.Payout{}, Internal("could not read merchant balance")
	}
	if amount == 0 {
		amount = balance.Available
	}
	if amount <= 0 || amount > balance.Available {
		return domain.Payout{}, BadRequest("amount must be positive and no greater than the available balance")
	}
	now := s.now().UTC()
	payout := domain.Payout{
		ID: newID("po"), MerchantID: merchantID, Currency: currency,
		Amount: amount, Status: domain.PayoutPending,
		Destination: strings.TrimSpace(destination), CreatedAt: now,
	}
	journal := domain.LedgerJournalEntry{
		ID: newID("je"), MerchantID: merchantID,
		ReferenceType: "payout_initiated", ReferenceID: payout.ID,
		Currency: currency, Description: "Reserve available merchant funds for payout",
		CreatedAt: now,
		Lines: []domain.LedgerLine{
			{AccountCode: domain.AccountMerchantAvailable, OwnerID: merchantID, Debit: amount},
			{AccountCode: domain.AccountMerchantPayoutInTransit, OwnerID: merchantID, Credit: amount},
		},
	}
	if err := s.repo.CreatePayout(payout, journal); err != nil {
		return domain.Payout{}, MapStoreError(err, "payout")
	}
	return payout, nil
}

func (s *FinancialService) GetPayout(id string) (domain.Payout, error) {
	payout, err := s.repo.GetPayout(id)
	if err != nil {
		return domain.Payout{}, MapStoreError(err, "payout")
	}
	return payout, nil
}

func (s *FinancialService) MarkPayoutPaid(id string) (domain.Payout, error) {
	payout, err := s.repo.GetPayout(id)
	if err != nil {
		return domain.Payout{}, MapStoreError(err, "payout")
	}
	if payout.Status != domain.PayoutPending {
		return domain.Payout{}, Conflict("only a pending payout can be marked paid")
	}
	now := s.now().UTC()
	processorReference := newID("bankref") // Simulated bank-transfer reference.
	journal := domain.LedgerJournalEntry{
		ID: newID("je"), MerchantID: payout.MerchantID,
		ReferenceType: "payout_paid", ReferenceID: payout.ID,
		Currency: payout.Currency, Description: "Complete simulated merchant payout",
		CreatedAt: now,
		Lines: []domain.LedgerLine{
			{AccountCode: domain.AccountMerchantPayoutInTransit, OwnerID: payout.MerchantID, Debit: payout.Amount},
			{AccountCode: domain.AccountProcessorClearing, OwnerID: domain.SystemOwnerID, Credit: payout.Amount},
		},
	}
	updated := payout
	updated.Status = domain.PayoutPaid
	updated.ProcessorReference = processorReference
	updated.PaidAt = &now
	event := s.newFinancialEvent("payout.paid", payout.ID, updated, now)
	if err := s.repo.MarkPayoutPaid(payout.ID, processorReference, journal, event, now); err != nil {
		return domain.Payout{}, MapStoreError(err, "payout")
	}
	return updated, nil
}

func (s *FinancialService) newFinancialEvent(eventType, aggregateID string, object any, createdAt time.Time) domain.OutboxEvent {
	eventID := newID("evt")
	objectJSON, _ := json.Marshal(object)
	payload, _ := json.Marshal(struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Type    string `json:"type"`
		Created int64  `json:"created"`
		Data    struct {
			Object json.RawMessage `json:"object"`
		} `json:"data"`
	}{
		ID: eventID, Object: "event", Type: eventType, Created: createdAt.Unix(),
		Data: struct {
			Object json.RawMessage `json:"object"`
		}{Object: objectJSON},
	})
	return domain.OutboxEvent{
		ID: eventID, Type: eventType, AggregateID: aggregateID,
		Payload: payload, Status: domain.OutboxPending,
		AvailableAt: createdAt, CreatedAt: createdAt,
	}
}

func normalizeMerchantID(merchantID string) string {
	if strings.TrimSpace(merchantID) == "" {
		return domain.DemoMerchantID
	}
	return strings.TrimSpace(merchantID)
}

func normalizeCurrency(currency string) (string, error) {
	currency = strings.ToUpper(strings.TrimSpace(currency))
	if currency == "" {
		currency = "INR"
	}
	if len(currency) != 3 {
		return "", BadRequest("currency must be a three-letter code")
	}
	return currency, nil
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
