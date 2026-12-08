package store

import (
	"testing"

	"github.com/example/payrail/internal/domain"
)

func TestCaptureJournalMustPostToExpectedAccounts(t *testing.T) {
	capture := domain.Capture{
		ID: "cap_123", PaymentIntentID: "pi_123", MerchantID: domain.DemoMerchantID,
		ProcessorCaptureID: "pcap_123", Amount: 49900, FeeAmount: 1447,
		NetAmount: 48453, Currency: "INR",
	}
	valid := domain.LedgerJournalEntry{
		ID: "je_valid", MerchantID: domain.DemoMerchantID,
		ReferenceType: "capture", ReferenceID: capture.ID, Currency: "INR",
		Lines: []domain.LedgerLine{
			{AccountCode: domain.AccountProcessorClearing, OwnerID: domain.SystemOwnerID, Debit: 49900},
			{AccountCode: domain.AccountMerchantPending, OwnerID: domain.DemoMerchantID, Credit: 48453},
			{AccountCode: domain.AccountProcessingFeeRevenue, OwnerID: domain.SystemOwnerID, Credit: 1447},
		},
	}
	if err := validateCaptureJournal(capture, valid); err != nil {
		t.Fatalf("valid capture journal rejected: %v", err)
	}

	// This journal balances mathematically, but credits the merchant's
	// available balance instead of pending funds. It must still be rejected.
	wrongButBalanced := valid.Clone()
	wrongButBalanced.Lines[1].AccountCode = domain.AccountMerchantAvailable
	if err := validateCaptureJournal(capture, wrongButBalanced); err == nil {
		t.Fatal("expected balanced journal with incorrect account to be rejected")
	}
}

func TestRefundReservationJournalMustMatchFundAllocation(t *testing.T) {
	refund := domain.Refund{
		ID: "re_123", MerchantID: domain.DemoMerchantID, Amount: 10000,
		Currency: "INR", PendingReserved: 7000, AvailableReserved: 3000,
	}
	valid := domain.LedgerJournalEntry{
		ID: "je_refund", MerchantID: domain.DemoMerchantID,
		ReferenceType: "refund_reserved", ReferenceID: refund.ID, Currency: "INR",
		Lines: []domain.LedgerLine{
			{AccountCode: domain.AccountMerchantPending, OwnerID: domain.DemoMerchantID, Debit: 7000},
			{AccountCode: domain.AccountMerchantAvailable, OwnerID: domain.DemoMerchantID, Debit: 3000},
			{AccountCode: domain.AccountMerchantRefundPayable, OwnerID: domain.DemoMerchantID, Credit: 10000},
		},
	}
	if err := validateRefundReservationJournal(refund, valid); err != nil {
		t.Fatalf("valid refund reservation journal rejected: %v", err)
	}

	wrongButBalanced := valid.Clone()
	wrongButBalanced.Lines[0].Debit = 6000
	wrongButBalanced.Lines[1].Debit = 4000
	if err := validateRefundReservationJournal(refund, wrongButBalanced); err == nil {
		t.Fatal("expected journal with incorrect pending/available split to be rejected")
	}
}
