package store

import (
	"sort"
	"strings"
	"time"

	"github.com/example/payrail/internal/domain"
)

const defaultRefundReconciliationGracePeriod = 30 * time.Second

func (r *MemoryRepository) SaveCapturedPaymentState(intent domain.PaymentIntent, attempt *domain.PaymentAttempt, event domain.OutboxEvent, capture domain.Capture, journal domain.LedgerJournalEntry) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	current, ok := r.intents[intent.ID]
	if !ok {
		return ErrNotFound
	}
	expectedVersion := intent.Version
	if expectedVersion < 1 {
		expectedVersion = 1
	}
	if current.Version != expectedVersion {
		return ErrConflict
	}
	if err := validateCaptureRecord(intent, capture); err != nil {
		return ErrConflict
	}
	if attempt != nil {
		if attempt.PaymentIntentID != intent.ID {
			return ErrConflict
		}
		if _, ok := r.methods[attempt.PaymentMethodID]; !ok {
			return ErrNotFound
		}
	}
	if _, exists := r.captures[capture.ID]; exists || r.capturesByIntent[intent.ID] != "" {
		return ErrConflict // This project models one final capture per PaymentIntent.
	}
	if err := validateFinancialEvent(event, "payment_intent.succeeded", intent.ID); err != nil {
		return err
	}
	if err := validateCaptureJournal(capture, journal); err != nil {
		return err
	}
	if _, exists := r.outboxEvents[event.ID]; exists {
		return ErrConflict
	}
	if err := r.appendJournalLocked(journal); err != nil {
		return err
	}
	intent.Version = expectedVersion + 1
	r.intents[intent.ID] = intent.Clone()
	if attempt != nil {
		if _, exists := r.attempts[attempt.ID]; !exists {
			r.attemptsByIntent[intent.ID] = append(r.attemptsByIntent[intent.ID], attempt.ID)
		}
		r.attempts[attempt.ID] = *attempt
	}
	r.captures[capture.ID] = capture
	r.capturesByIntent[intent.ID] = capture.ID
	r.addOutboxEventLocked(event)
	delete(r.reconciliationFailures, intent.ID)
	return nil
}

func (r *MemoryRepository) ReserveRefund(refund domain.Refund, journal domain.LedgerJournalEntry, event domain.OutboxEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	intent, ok := r.intents[refund.PaymentIntentID]
	if !ok {
		return ErrNotFound
	}
	if refund.ID == "" || refund.Status != domain.RefundPending || refund.Amount <= 0 || refund.Currency != intent.Currency || refund.MerchantID != intent.MerchantID {
		return ErrConflict
	}
	if refund.ReconcileAfter.IsZero() {
		refund.ReconcileAfter = refund.CreatedAt.Add(defaultRefundReconciliationGracePeriod)
	}
	if intent.Status != domain.StatusSucceeded || intent.AmountReceived <= 0 {
		return ErrConflict
	}
	if refund.Amount > intent.AmountReceived-intent.AmountRefunded-intent.AmountRefundPending {
		return ErrConflict
	}
	captureID := r.capturesByIntent[intent.ID]
	if captureID == "" || refund.CaptureID != captureID {
		return ErrConflict
	}
	if _, exists := r.refunds[refund.ID]; exists {
		return ErrConflict
	}
	pending := r.ledgerBalanceLocked(refund.MerchantID, refund.Currency, domain.AccountMerchantPending)
	if refund.PendingReserved > max64(pending, 0) {
		return ErrConflict
	}
	if err := validateRefundReservationJournal(refund, journal); err != nil {
		return err
	}
	if err := validateFinancialEvent(event, "refund.created", refund.ID); err != nil {
		return err
	}
	if _, exists := r.outboxEvents[event.ID]; exists {
		return ErrConflict
	}
	intent.AmountRefundPending += refund.Amount
	intent.UpdatedAt = refund.UpdatedAt
	intent.Version++
	if err := r.appendJournalLocked(journal); err != nil {
		return err
	}
	r.intents[intent.ID] = intent
	r.refunds[refund.ID] = refund
	r.refundsByIntent[intent.ID] = append(r.refundsByIntent[intent.ID], refund.ID)
	r.addOutboxEventLocked(event)
	return nil
}

func (r *MemoryRepository) CompleteRefund(refundID, processorReference string, journal domain.LedgerJournalEntry, event domain.OutboxEvent, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	refund, ok := r.refunds[refundID]
	if !ok {
		return ErrNotFound
	}
	if refund.Status == domain.RefundSucceeded {
		// A second API/worker finalizer for the same processor operation is a
		// successful replay. Do not attempt to append a second journal.
		if refund.ProcessorReference == processorReference {
			return nil
		}
		return ErrConflict
	}
	if refund.Status != domain.RefundPending {
		return ErrConflict
	}
	intent, ok := r.intents[refund.PaymentIntentID]
	if !ok {
		return ErrNotFound
	}
	if intent.AmountRefundPending < refund.Amount {
		return ErrConflict
	}
	if err := validateRefundCompletionJournal(refund, journal); err != nil {
		return err
	}
	if err := validateFinancialEvent(event, "refund.updated", refund.ID); err != nil {
		return err
	}
	if _, exists := r.outboxEvents[event.ID]; exists {
		return ErrConflict
	}
	intent.AmountRefundPending -= refund.Amount
	intent.AmountRefunded += refund.Amount
	intent.UpdatedAt = now
	intent.Version++
	refund.Status = domain.RefundSucceeded
	refund.ProcessorReference = processorReference
	refund.UpdatedAt = now
	refund.ReconciliationFailures = 0
	refund.ReconciliationLockedBy = ""
	refund.ReconciliationLockedUntil = time.Time{}
	if err := r.appendJournalLocked(journal); err != nil {
		return err
	}
	r.intents[intent.ID] = intent
	r.refunds[refund.ID] = refund
	r.addOutboxEventLocked(event)
	return nil
}

func (r *MemoryRepository) GetRefund(id string) (domain.Refund, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	refund, ok := r.refunds[id]
	if !ok {
		return domain.Refund{}, ErrNotFound
	}
	return refund, nil
}

func (r *MemoryRepository) ListRefunds(paymentIntentID string, limit int) ([]domain.Refund, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, ok := r.intents[paymentIntentID]; !ok {
		return nil, ErrNotFound
	}
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	ids := r.refundsByIntent[paymentIntentID]
	result := make([]domain.Refund, 0, minInt(limit, len(ids)))
	for i := len(ids) - 1; i >= 0 && len(result) < limit; i-- {
		result = append(result, r.refunds[ids[i]])
	}
	return result, nil
}

// ListPendingRefunds is a bounded diagnostic listing of all pending refund
// reservations. Reconciliation workers must use ClaimPendingRefunds instead,
// so eligibility and exclusive lease ownership are enforced.
func (r *MemoryRepository) ListPendingRefunds(limit int) ([]domain.Refund, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	result := make([]domain.Refund, 0)
	for _, refund := range r.refunds {
		if refund.Status == domain.RefundPending {
			result = append(result, refund)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].CreatedAt.Equal(result[j].CreatedAt) {
			return result[i].ID < result[j].ID
		}
		return result[i].CreatedAt.Before(result[j].CreatedAt)
	})
	if len(result) > limit {
		result = result[:limit]
	}
	return result, nil
}

// ClaimPendingRefunds atomically leases only due pending refunds. The memory
// repository's mutex provides the same exclusive ownership semantics as the
// PostgreSQL implementation's FOR UPDATE SKIP LOCKED claim.
func (r *MemoryRepository) ClaimPendingRefunds(workerID string, limit int, lease time.Duration, now time.Time) ([]domain.Refund, error) {
	if strings.TrimSpace(workerID) == "" || lease <= 0 {
		return nil, ErrConflict
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	now = now.UTC()
	r.mu.Lock()
	defer r.mu.Unlock()

	candidates := make([]domain.Refund, 0)
	for _, refund := range r.refunds {
		if refund.Status != domain.RefundPending {
			continue
		}
		if !refund.ReconcileAfter.IsZero() && refund.ReconcileAfter.After(now) {
			continue
		}
		if refund.ReconciliationLockedBy != "" && refund.ReconciliationLockedUntil.After(now) {
			continue
		}
		candidates = append(candidates, refund)
	}
	sort.Slice(candidates, func(i, j int) bool {
		left, right := candidates[i], candidates[j]
		if !left.ReconcileAfter.Equal(right.ReconcileAfter) {
			if left.ReconcileAfter.IsZero() {
				return true
			}
			if right.ReconcileAfter.IsZero() {
				return false
			}
			return left.ReconcileAfter.Before(right.ReconcileAfter)
		}
		if left.CreatedAt.Equal(right.CreatedAt) {
			return left.ID < right.ID
		}
		return left.CreatedAt.Before(right.CreatedAt)
	})
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}

	claimed := make([]domain.Refund, 0, len(candidates))
	for _, refund := range candidates {
		refund.ReconciliationLockedBy = workerID
		refund.ReconciliationLockedUntil = now.Add(lease)
		r.refunds[refund.ID] = refund
		claimed = append(claimed, refund)
	}
	return claimed, nil
}

// ReleasePendingRefundClaim is owner-checked so a stale worker cannot release
// a lease that has expired and already been acquired by another worker.
func (r *MemoryRepository) ReleasePendingRefundClaim(refundID, workerID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	refund, exists := r.refunds[refundID]
	if exists && refund.ReconciliationLockedBy == workerID {
		refund.ReconciliationLockedBy = ""
		refund.ReconciliationLockedUntil = time.Time{}
		r.refunds[refundID] = refund
	}
	return nil
}

// DeferPendingRefundReconciliation releases the lease and schedules a
// persisted exponential retry after a failed reconciliation attempt.
func (r *MemoryRepository) DeferPendingRefundReconciliation(refundID, workerID string, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	refund, exists := r.refunds[refundID]
	if !exists {
		return ErrNotFound
	}
	if refund.ReconciliationLockedBy != workerID {
		return ErrConflict
	}
	if refund.Status != domain.RefundPending {
		refund.ReconciliationLockedBy = ""
		refund.ReconciliationLockedUntil = time.Time{}
		r.refunds[refundID] = refund
		return nil
	}
	refund.ReconcileAfter = now.UTC().Add(reconciliationFailureBackoff(refund.ReconciliationFailures))
	refund.ReconciliationFailures++
	refund.ReconciliationLockedBy = ""
	refund.ReconciliationLockedUntil = time.Time{}
	r.refunds[refundID] = refund
	return nil
}

// MarkRefundReconciliationEligible is used after the API's processor call
// returns an ambiguous result. At that point the API is no longer attempting
// processor completion, so the durable reservation can be recovered now.
func (r *MemoryRepository) MarkRefundReconciliationEligible(refundID string, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	refund, exists := r.refunds[refundID]
	if !exists {
		return ErrNotFound
	}
	if refund.Status == domain.RefundPending && (refund.ReconcileAfter.IsZero() || now.Before(refund.ReconcileAfter)) {
		refund.ReconcileAfter = now.UTC()
		r.refunds[refundID] = refund
	}
	return nil
}

func (r *MemoryRepository) GetCaptureByPaymentIntent(paymentIntentID string) (domain.Capture, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	id := r.capturesByIntent[paymentIntentID]
	if id == "" {
		return domain.Capture{}, ErrNotFound
	}
	return r.captures[id], nil
}

func (r *MemoryRepository) GetBalance(merchantID, currency string) (domain.Balance, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.balanceLocked(merchantID, strings.ToUpper(currency)), nil
}

func (r *MemoryRepository) balanceLocked(merchantID, currency string) domain.Balance {
	return domain.Balance{
		MerchantID: merchantID, Currency: currency,
		Pending:        r.ledgerBalanceLocked(merchantID, currency, domain.AccountMerchantPending),
		Available:      r.ledgerBalanceLocked(merchantID, currency, domain.AccountMerchantAvailable),
		RefundsPending: r.ledgerBalanceLocked(merchantID, currency, domain.AccountMerchantRefundPayable),
		InTransit:      r.ledgerBalanceLocked(merchantID, currency, domain.AccountMerchantPayoutInTransit),
	}
}

// Merchant liability accounts have a normal credit balance, so their balance
// is credits minus debits. The ledger itself remains the source of truth.
func (r *MemoryRepository) ledgerBalanceLocked(ownerID, currency, accountCode string) int64 {
	var balance int64
	for _, journal := range r.ledgerJournals {
		if journal.Currency != currency {
			continue
		}
		for _, line := range journal.Lines {
			if line.OwnerID == ownerID && line.AccountCode == accountCode {
				balance += line.Credit - line.Debit
			}
		}
	}
	return balance
}

func (r *MemoryRepository) appendJournalLocked(journal domain.LedgerJournalEntry) error {
	if err := journal.Validate(); err != nil {
		return err
	}
	if _, exists := r.ledgerJournals[journal.ID]; exists {
		return ErrConflict
	}
	for _, existing := range r.ledgerJournals {
		if existing.ReferenceType == journal.ReferenceType && existing.ReferenceID == journal.ReferenceID {
			return ErrConflict
		}
	}
	r.ledgerJournals[journal.ID] = journal.Clone()
	r.ledgerJournalOrder = append(r.ledgerJournalOrder, journal.ID)
	return nil
}

func (r *MemoryRepository) ListLedgerJournalEntries(merchantID, currency string, limit int) ([]domain.LedgerJournalEntry, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	result := make([]domain.LedgerJournalEntry, 0)
	for i := len(r.ledgerJournalOrder) - 1; i >= 0 && len(result) < limit; i-- {
		journal := r.ledgerJournals[r.ledgerJournalOrder[i]]
		if journal.MerchantID == merchantID && journal.Currency == currency {
			result = append(result, journal.Clone())
		}
	}
	return result, nil
}

func (r *MemoryRepository) ListUnsettledCaptures(merchantID, currency string) ([]domain.Capture, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make([]domain.Capture, 0)
	for _, capture := range r.captures {
		if capture.MerchantID == merchantID && capture.Currency == currency && capture.SettlementBatchID == "" {
			result = append(result, capture)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].CapturedAt.Before(result[j].CapturedAt) })
	return result, nil
}

func (r *MemoryRepository) CreateSettlementBatch(batch domain.SettlementBatch, journal domain.LedgerJournalEntry, captureIDs []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.settlementBatches[batch.ID]; exists || batch.ID == "" || batch.MerchantID == "" || batch.Amount <= 0 || len(captureIDs) == 0 || batch.CaptureCount != len(captureIDs) {
		return ErrConflict
	}
	pending := r.ledgerBalanceLocked(batch.MerchantID, batch.Currency, domain.AccountMerchantPending)
	if batch.Amount != pending {
		return ErrConflict // The service's balance snapshot changed before settlement committed.
	}
	seen := make(map[string]struct{}, len(captureIDs))
	for _, id := range captureIDs {
		if _, duplicate := seen[id]; duplicate {
			return ErrConflict
		}
		seen[id] = struct{}{}
		capture, ok := r.captures[id]
		if !ok || capture.MerchantID != batch.MerchantID || capture.Currency != batch.Currency || capture.SettlementBatchID != "" {
			return ErrConflict
		}
	}
	unsettledCount := 0
	for _, capture := range r.captures {
		if capture.MerchantID == batch.MerchantID && capture.Currency == batch.Currency && capture.SettlementBatchID == "" {
			unsettledCount++
			if _, included := seen[capture.ID]; !included {
				return ErrConflict
			}
		}
	}
	if unsettledCount != len(seen) {
		return ErrConflict
	}
	if err := validateSettlementJournal(batch, journal); err != nil {
		return err
	}
	if err := r.appendJournalLocked(journal); err != nil {
		return err
	}
	for _, id := range captureIDs {
		capture := r.captures[id]
		capture.SettlementBatchID = batch.ID
		r.captures[id] = capture
	}
	if batch.SettledAt == nil {
		now := batch.CreatedAt
		batch.SettledAt = &now
	}
	r.settlementBatches[batch.ID] = batch
	return nil
}

func (r *MemoryRepository) GetSettlementBatch(id string) (domain.SettlementBatch, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	batch, ok := r.settlementBatches[id]
	if !ok {
		return domain.SettlementBatch{}, ErrNotFound
	}
	if batch.SettledAt != nil {
		value := *batch.SettledAt
		batch.SettledAt = &value
	}
	return batch, nil
}

func (r *MemoryRepository) CreatePayout(payout domain.Payout, journal domain.LedgerJournalEntry) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.payouts[payout.ID]; exists || payout.ID == "" || payout.MerchantID == "" || payout.Amount <= 0 || payout.Status != domain.PayoutPending {
		return ErrConflict
	}
	available := r.ledgerBalanceLocked(payout.MerchantID, payout.Currency, domain.AccountMerchantAvailable)
	if payout.Amount > available {
		return ErrConflict
	}
	if err := validatePayoutInitiationJournal(payout, journal); err != nil {
		return err
	}
	if err := r.appendJournalLocked(journal); err != nil {
		return err
	}
	r.payouts[payout.ID] = payout
	return nil
}

func (r *MemoryRepository) GetPayout(id string) (domain.Payout, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	payout, ok := r.payouts[id]
	if !ok {
		return domain.Payout{}, ErrNotFound
	}
	if payout.PaidAt != nil {
		value := *payout.PaidAt
		payout.PaidAt = &value
	}
	return payout, nil
}

func (r *MemoryRepository) MarkPayoutPaid(payoutID, processorReference string, journal domain.LedgerJournalEntry, event domain.OutboxEvent, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	payout, ok := r.payouts[payoutID]
	if !ok {
		return ErrNotFound
	}
	if payout.Status != domain.PayoutPending {
		return ErrConflict
	}
	if err := validatePayoutCompletionJournal(payout, journal); err != nil {
		return err
	}
	if err := validateFinancialEvent(event, "payout.paid", payout.ID); err != nil {
		return err
	}
	if _, exists := r.outboxEvents[event.ID]; exists {
		return ErrConflict
	}
	if err := r.appendJournalLocked(journal); err != nil {
		return err
	}
	payout.Status = domain.PayoutPaid
	payout.ProcessorReference = processorReference
	payout.PaidAt = timePointer(now)
	r.payouts[payoutID] = payout
	r.addOutboxEventLocked(event)
	return nil
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
