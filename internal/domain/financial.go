package domain

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	DemoMerchantID = "merch_demo"
	SystemOwnerID  = "system"

	AccountProcessorClearing       = "processor_clearing"
	AccountMerchantPending         = "merchant_pending"
	AccountMerchantAvailable       = "merchant_available"
	AccountProcessingFeeRevenue    = "processing_fee_revenue"
	AccountMerchantRefundPayable   = "merchant_refund_payable"
	AccountMerchantPayoutInTransit = "merchant_payout_in_transit"
)

type Capture struct {
	ID                 string    `json:"id"`
	PaymentIntentID    string    `json:"payment_intent_id"`
	MerchantID         string    `json:"merchant_id"`
	ProcessorCaptureID string    `json:"processor_capture_id"`
	ProcessorReference string    `json:"processor_reference,omitempty"`
	Amount             int64     `json:"amount"`
	FeeAmount          int64     `json:"fee_amount"`
	NetAmount          int64     `json:"net_amount"`
	Currency           string    `json:"currency"`
	CapturedAt         time.Time `json:"captured_at"`
	SettlementBatchID  string    `json:"settlement_batch_id,omitempty"`
}

type RefundStatus string

const (
	RefundPending   RefundStatus = "pending"
	RefundSucceeded RefundStatus = "succeeded"
	RefundFailed    RefundStatus = "failed"
)

type Refund struct {
	ID                 string       `json:"id"`
	PaymentIntentID    string       `json:"payment_intent_id"`
	CaptureID          string       `json:"capture_id"`
	MerchantID         string       `json:"merchant_id"`
	Amount             int64        `json:"amount"`
	Currency           string       `json:"currency"`
	Status             RefundStatus `json:"status"`
	Reason             string       `json:"reason,omitempty"`
	ProcessorReference string       `json:"processor_reference,omitempty"`
	FailureCode        string       `json:"failure_code,omitempty"`
	PendingReserved    int64        `json:"-"`
	AvailableReserved  int64        `json:"-"`
	CreatedAt          time.Time    `json:"created_at"`
	UpdatedAt          time.Time    `json:"updated_at"`
	// Reconciliation fields are durable worker metadata. They are deliberately
	// omitted from the public refund representation and do not affect the
	// refund's financial state or ledger version.
	ReconcileAfter            time.Time `json:"-"`
	ReconciliationFailures    int       `json:"-"`
	ReconciliationLockedBy    string    `json:"-"`
	ReconciliationLockedUntil time.Time `json:"-"`
}

type LedgerLine struct {
	AccountCode string `json:"account_code"`
	OwnerID     string `json:"owner_id"`
	Debit       int64  `json:"debit"`
	Credit      int64  `json:"credit"`
}

type LedgerJournalEntry struct {
	ID            string       `json:"id"`
	MerchantID    string       `json:"merchant_id"`
	ReferenceType string       `json:"reference_type"`
	ReferenceID   string       `json:"reference_id"`
	Currency      string       `json:"currency"`
	Description   string       `json:"description"`
	Lines         []LedgerLine `json:"lines"`
	CreatedAt     time.Time    `json:"created_at"`
}

func (j LedgerJournalEntry) Validate() error {
	if j.ID == "" || j.MerchantID == "" || j.ReferenceType == "" || j.ReferenceID == "" {
		return errors.New("ledger journal identity fields are required")
	}
	currency := strings.ToUpper(strings.TrimSpace(j.Currency))
	if len(currency) != 3 {
		return errors.New("ledger journal currency must be a three-letter code")
	}
	if len(j.Lines) < 2 {
		return errors.New("ledger journal must contain at least two postings")
	}
	var debits, credits int64
	for _, line := range j.Lines {
		if strings.TrimSpace(line.AccountCode) == "" || strings.TrimSpace(line.OwnerID) == "" {
			return errors.New("ledger posting account and owner are required")
		}
		if line.Debit < 0 || line.Credit < 0 || (line.Debit == 0) == (line.Credit == 0) {
			return errors.New("each ledger posting must have exactly one positive debit or credit")
		}
		if debits > int64(^uint64(0)>>1)-line.Debit || credits > int64(^uint64(0)>>1)-line.Credit {
			return errors.New("ledger journal amount overflow")
		}
		debits += line.Debit
		credits += line.Credit
	}
	if debits == 0 || debits != credits {
		return fmt.Errorf("ledger journal is unbalanced: debits=%d credits=%d", debits, credits)
	}
	return nil
}

func (j LedgerJournalEntry) Clone() LedgerJournalEntry {
	j.Lines = append([]LedgerLine(nil), j.Lines...)
	return j
}

type Balance struct {
	MerchantID     string `json:"merchant_id"`
	Currency       string `json:"currency"`
	Pending        int64  `json:"pending"`
	Available      int64  `json:"available"`
	RefundsPending int64  `json:"refunds_pending"`
	InTransit      int64  `json:"in_transit"`
}

type SettlementBatch struct {
	ID           string     `json:"id"`
	MerchantID   string     `json:"merchant_id"`
	Currency     string     `json:"currency"`
	Amount       int64      `json:"amount"`
	CaptureCount int        `json:"capture_count"`
	Status       string     `json:"status"`
	CreatedAt    time.Time  `json:"created_at"`
	SettledAt    *time.Time `json:"settled_at,omitempty"`
}

type PayoutStatus string

const (
	PayoutPending PayoutStatus = "pending"
	PayoutPaid    PayoutStatus = "paid"
)

type Payout struct {
	ID                 string       `json:"id"`
	MerchantID         string       `json:"merchant_id"`
	Currency           string       `json:"currency"`
	Amount             int64        `json:"amount"`
	Status             PayoutStatus `json:"status"`
	Destination        string       `json:"destination,omitempty"`
	ProcessorReference string       `json:"processor_reference,omitempty"`
	CreatedAt          time.Time    `json:"created_at"`
	PaidAt             *time.Time   `json:"paid_at,omitempty"`
}
