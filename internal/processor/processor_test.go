package processor

import (
	"context"
	"testing"
)

func TestCaptureIsIdempotentAndRejectsParameterMismatch(t *testing.T) {
	processor := NewSimulatedProcessor()
	req := CaptureRequest{
		IdempotencyKey: "pi_test/capture/1", PaymentIntentID: "pi_test",
		AuthorizationID: "auth_test", Amount: 49900, Currency: "INR",
	}
	first, err := processor.Capture(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	second, err := processor.Capture(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("replayed capture differs: first=%#v second=%#v", first, second)
	}
	changed := req
	changed.Amount = 42000
	if _, err := processor.Capture(context.Background(), changed); err == nil {
		t.Fatal("expected idempotency key reuse with changed amount to fail")
	}
}

func TestRefundIsIdempotentAndRejectsParameterMismatch(t *testing.T) {
	processor := NewSimulatedProcessor()
	req := RefundRequest{
		IdempotencyKey: "re_test", RefundID: "re_test", PaymentIntentID: "pi_test",
		CaptureID: "cap_test", Amount: 10000, Currency: "INR",
	}
	first, err := processor.Refund(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	second, err := processor.Refund(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("replayed refund differs: first=%#v second=%#v", first, second)
	}
	changed := req
	changed.Amount = 12000
	if _, err := processor.Refund(context.Background(), changed); err == nil {
		t.Fatal("expected idempotency key reuse with changed amount to fail")
	}
}
