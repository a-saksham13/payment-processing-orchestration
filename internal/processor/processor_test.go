package processor

import (
	"context"
	"testing"

	"github.com/example/payrail/internal/domain"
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

func TestAuthorizationLookupRecoversAcceptedAmbiguousOperation(t *testing.T) {
	processor := NewSimulatedProcessor()
	req := AuthorizationRequest{
		IdempotencyKey: "pat_test", PaymentIntentID: "pi_test",
		PaymentMethod: domain.PaymentMethod{ID: "pm_test", TestScenario: domain.ScenarioAmbiguous},
		Amount:        10000, Currency: "INR",
	}
	response, err := processor.Authorize(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if response.Outcome != OutcomeUnknown {
		t.Fatalf("outcome=%s, want unknown", response.Outcome)
	}
	lookup, err := processor.LookupAuthorization(context.Background(), req.IdempotencyKey)
	if err != nil {
		t.Fatal(err)
	}
	if !lookup.Found || lookup.Result.Outcome != OutcomeAuthorized || lookup.Result.AuthorizationID == "" {
		t.Fatalf("lookup did not recover authoritative authorization: %#v", lookup)
	}
}

func TestPostSuccessFailureLeavesCaptureAvailableForLookup(t *testing.T) {
	processor := NewSimulatedProcessor()
	if err := processor.InjectPostSuccessFailure("capture", 1); err != nil {
		t.Fatal(err)
	}
	req := CaptureRequest{IdempotencyKey: "pi_test/capture/1", PaymentIntentID: "pi_test", AuthorizationID: "auth_test", Amount: 10000, Currency: "INR"}
	result, err := processor.Capture(context.Background(), req)
	if err == nil || result.CaptureID == "" {
		t.Fatalf("expected lost response with processor success, result=%#v err=%v", result, err)
	}
	lookup, err := processor.LookupCapture(context.Background(), req.IdempotencyKey)
	if err != nil {
		t.Fatal(err)
	}
	if !lookup.Found || lookup.Result.CaptureID != result.CaptureID || lookup.Request.Amount != req.Amount {
		t.Fatalf("lookup failed to recover capture: %#v", lookup)
	}
}
