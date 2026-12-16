package store

import (
	"fmt"
	"time"

	"github.com/example/payrail/internal/domain"
)

// FinancialRepository stores captures, refunds, ledger journals, settlement
// batches, and payouts. Methods that change a financial record and its journal
// must commit both together.
type FinancialRepository interface {
	SaveCapturedPaymentState(domain.PaymentIntent, *domain.PaymentAttempt, domain.OutboxEvent, domain.Capture, domain.LedgerJournalEntry) error
	ReserveRefund(domain.Refund, domain.LedgerJournalEntry, domain.OutboxEvent) error
	CompleteRefund(refundID, processorReference string, journal domain.LedgerJournalEntry, event domain.OutboxEvent, now time.Time) error
	GetRefund(id string) (domain.Refund, error)
	ListRefunds(paymentIntentID string, limit int) ([]domain.Refund, error)
	// ListPendingRefunds is diagnostic-only; workers must use ClaimPendingRefunds.
	ListPendingRefunds(limit int) ([]domain.Refund, error)
	ClaimPendingRefunds(workerID string, limit int, lease time.Duration, now time.Time) ([]domain.Refund, error)
	ReleasePendingRefundClaim(refundID, workerID string) error
	DeferPendingRefundReconciliation(refundID, workerID string, now time.Time) error
	MarkRefundReconciliationEligible(refundID string, now time.Time) error
	GetCaptureByPaymentIntent(paymentIntentID string) (domain.Capture, error)
	GetBalance(merchantID, currency string) (domain.Balance, error)
	ListLedgerJournalEntries(merchantID, currency string, limit int) ([]domain.LedgerJournalEntry, error)
	ListUnsettledCaptures(merchantID, currency string) ([]domain.Capture, error)
	CreateSettlementBatch(domain.SettlementBatch, domain.LedgerJournalEntry, []string) error
	GetSettlementBatch(id string) (domain.SettlementBatch, error)
	CreatePayout(domain.Payout, domain.LedgerJournalEntry) error
	GetPayout(id string) (domain.Payout, error)
	MarkPayoutPaid(payoutID, processorReference string, journal domain.LedgerJournalEntry, event domain.OutboxEvent, now time.Time) error
}

func validateFinancialJournal(j domain.LedgerJournalEntry, referenceType, referenceID, merchantID, currency string) error {
	if err := j.Validate(); err != nil {
		return err
	}
	if j.ReferenceType != referenceType || j.ReferenceID != referenceID || j.MerchantID != merchantID || j.Currency != currency {
		return ErrConflict
	}
	return nil
}

var _ FinancialRepository = (*MemoryRepository)(nil)
var _ FinancialRepository = (*PostgresRepository)(nil)

type ledgerPostingKey struct {
	account string
	owner   string
}

type ledgerPostingAmounts struct {
	debit  int64
	credit int64
}

// validateJournalPostings checks the accounting meaning of a journal, not
// merely that its debits and credits happen to balance. A balanced journal
// posted to the wrong accounts is still an incorrect financial operation.
func validateJournalPostings(journal domain.LedgerJournalEntry, expected []domain.LedgerLine) error {
	actualTotals := make(map[ledgerPostingKey]ledgerPostingAmounts, len(journal.Lines))
	expectedTotals := make(map[ledgerPostingKey]ledgerPostingAmounts, len(expected))
	for _, line := range journal.Lines {
		key := ledgerPostingKey{account: line.AccountCode, owner: line.OwnerID}
		totals := actualTotals[key]
		if line.Debit > 0 {
			if totals.debit > int64(^uint64(0)>>1)-line.Debit {
				return fmt.Errorf("journal debit overflow for account %s", line.AccountCode)
			}
			totals.debit += line.Debit
		}
		if line.Credit > 0 {
			if totals.credit > int64(^uint64(0)>>1)-line.Credit {
				return fmt.Errorf("journal credit overflow for account %s", line.AccountCode)
			}
			totals.credit += line.Credit
		}
		actualTotals[key] = totals
	}
	for _, line := range expected {
		key := ledgerPostingKey{account: line.AccountCode, owner: line.OwnerID}
		totals := expectedTotals[key]
		if line.Debit > 0 {
			if totals.debit > int64(^uint64(0)>>1)-line.Debit {
				return fmt.Errorf("expected debit overflow for account %s", line.AccountCode)
			}
			totals.debit += line.Debit
		}
		if line.Credit > 0 {
			if totals.credit > int64(^uint64(0)>>1)-line.Credit {
				return fmt.Errorf("expected credit overflow for account %s", line.AccountCode)
			}
			totals.credit += line.Credit
		}
		expectedTotals[key] = totals
	}
	if len(actualTotals) != len(expectedTotals) {
		return fmt.Errorf("journal posts to unexpected accounts")
	}
	for key, expectedAmount := range expectedTotals {
		if actualTotals[key] != expectedAmount {
			return fmt.Errorf("journal posting mismatch for account %s owned by %s", key.account, key.owner)
		}
	}
	return nil
}

func validateFinancialEvent(event domain.OutboxEvent, expectedType, aggregateID string) error {
	if err := validateOutboxEvent(event, aggregateID); err != nil {
		return err
	}
	if event.Type != expectedType {
		return fmt.Errorf("expected outbox event %q, got %q", expectedType, event.Type)
	}
	return nil
}

func validateCaptureRecord(intent domain.PaymentIntent, capture domain.Capture) error {
	if capture.ID == "" || capture.ProcessorCaptureID == "" || capture.PaymentIntentID != intent.ID ||
		capture.MerchantID != intent.MerchantID || capture.Currency != intent.Currency ||
		capture.Amount <= 0 || capture.Amount != intent.AmountReceived ||
		capture.FeeAmount < 0 || capture.FeeAmount > capture.Amount ||
		capture.NetAmount != capture.Amount-capture.FeeAmount ||
		intent.Status != domain.StatusSucceeded || intent.AmountCapturable != 0 {
		return fmt.Errorf("capture record does not match the succeeded PaymentIntent")
	}
	return nil
}

func validateCaptureJournal(capture domain.Capture, journal domain.LedgerJournalEntry) error {
	if err := validateFinancialJournal(journal, "capture", capture.ID, capture.MerchantID, capture.Currency); err != nil {
		return err
	}
	expected := []domain.LedgerLine{
		{AccountCode: domain.AccountProcessorClearing, OwnerID: domain.SystemOwnerID, Debit: capture.Amount},
	}
	if capture.NetAmount > 0 {
		expected = append(expected, domain.LedgerLine{AccountCode: domain.AccountMerchantPending, OwnerID: capture.MerchantID, Credit: capture.NetAmount})
	}
	if capture.FeeAmount > 0 {
		expected = append(expected, domain.LedgerLine{AccountCode: domain.AccountProcessingFeeRevenue, OwnerID: domain.SystemOwnerID, Credit: capture.FeeAmount})
	}
	return validateJournalPostings(journal, expected)
}

func validateRefundReservationJournal(refund domain.Refund, journal domain.LedgerJournalEntry) error {
	if err := validateFinancialJournal(journal, "refund_reserved", refund.ID, refund.MerchantID, refund.Currency); err != nil {
		return err
	}
	if refund.PendingReserved < 0 || refund.AvailableReserved < 0 || refund.PendingReserved+refund.AvailableReserved != refund.Amount {
		return fmt.Errorf("refund reservation amounts do not sum to refund amount")
	}
	expected := make([]domain.LedgerLine, 0, 3)
	if refund.PendingReserved > 0 {
		expected = append(expected, domain.LedgerLine{AccountCode: domain.AccountMerchantPending, OwnerID: refund.MerchantID, Debit: refund.PendingReserved})
	}
	if refund.AvailableReserved > 0 {
		expected = append(expected, domain.LedgerLine{AccountCode: domain.AccountMerchantAvailable, OwnerID: refund.MerchantID, Debit: refund.AvailableReserved})
	}
	expected = append(expected, domain.LedgerLine{AccountCode: domain.AccountMerchantRefundPayable, OwnerID: refund.MerchantID, Credit: refund.Amount})
	return validateJournalPostings(journal, expected)
}

func validateRefundCompletionJournal(refund domain.Refund, journal domain.LedgerJournalEntry) error {
	if err := validateFinancialJournal(journal, "refund_succeeded", refund.ID, refund.MerchantID, refund.Currency); err != nil {
		return err
	}
	return validateJournalPostings(journal, []domain.LedgerLine{
		{AccountCode: domain.AccountMerchantRefundPayable, OwnerID: refund.MerchantID, Debit: refund.Amount},
		{AccountCode: domain.AccountProcessorClearing, OwnerID: domain.SystemOwnerID, Credit: refund.Amount},
	})
}

func validateSettlementJournal(batch domain.SettlementBatch, journal domain.LedgerJournalEntry) error {
	if err := validateFinancialJournal(journal, "settlement_batch", batch.ID, batch.MerchantID, batch.Currency); err != nil {
		return err
	}
	return validateJournalPostings(journal, []domain.LedgerLine{
		{AccountCode: domain.AccountMerchantPending, OwnerID: batch.MerchantID, Debit: batch.Amount},
		{AccountCode: domain.AccountMerchantAvailable, OwnerID: batch.MerchantID, Credit: batch.Amount},
	})
}

func validatePayoutInitiationJournal(payout domain.Payout, journal domain.LedgerJournalEntry) error {
	if err := validateFinancialJournal(journal, "payout_initiated", payout.ID, payout.MerchantID, payout.Currency); err != nil {
		return err
	}
	return validateJournalPostings(journal, []domain.LedgerLine{
		{AccountCode: domain.AccountMerchantAvailable, OwnerID: payout.MerchantID, Debit: payout.Amount},
		{AccountCode: domain.AccountMerchantPayoutInTransit, OwnerID: payout.MerchantID, Credit: payout.Amount},
	})
}

func validatePayoutCompletionJournal(payout domain.Payout, journal domain.LedgerJournalEntry) error {
	if err := validateFinancialJournal(journal, "payout_paid", payout.ID, payout.MerchantID, payout.Currency); err != nil {
		return err
	}
	return validateJournalPostings(journal, []domain.LedgerLine{
		{AccountCode: domain.AccountMerchantPayoutInTransit, OwnerID: payout.MerchantID, Debit: payout.Amount},
		{AccountCode: domain.AccountProcessorClearing, OwnerID: domain.SystemOwnerID, Credit: payout.Amount},
	})
}
