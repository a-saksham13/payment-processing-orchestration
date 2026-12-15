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

func TestProcessorObjectIDsAreStableAcrossRestartsAndScopedByIdempotencyKey(t *testing.T) {
	ctx := context.Background()
	firstProcessor := NewSimulatedProcessor()
	secondProcessor := NewSimulatedProcessor()

	firstRequest := CaptureRequest{
		IdempotencyKey: "pi_restart_a/capture/1", PaymentIntentID: "pi_restart_a",
		AuthorizationID: "auth_restart_a", Amount: 49900, Currency: "INR",
	}
	firstResult, err := firstProcessor.Capture(ctx, firstRequest)
	if err != nil {
		t.Fatal(err)
	}
	// A newly constructed processor represents a PayRail process restart. The
	// same operation key must map to the same provider-side identifiers.
	replayedAfterRestart, err := secondProcessor.Capture(ctx, firstRequest)
	if err != nil {
		t.Fatal(err)
	}
	if replayedAfterRestart != firstResult {
		t.Fatalf("capture IDs changed across restart: before=%#v after=%#v", firstResult, replayedAfterRestart)
	}

	secondRequest := firstRequest
	secondRequest.IdempotencyKey = "pi_restart_b/capture/1"
	secondRequest.PaymentIntentID = "pi_restart_b"
	secondRequest.AuthorizationID = "auth_restart_b"
	secondResult, err := secondProcessor.Capture(ctx, secondRequest)
	if err != nil {
		t.Fatal(err)
	}
	if secondResult.CaptureID == firstResult.CaptureID {
		t.Fatalf("different payment intents received the same processor capture ID %q", firstResult.CaptureID)
	}

	authorizationRequest := AuthorizationRequest{
		IdempotencyKey: "pat_restart_a", PaymentIntentID: "pi_restart_a",
		PaymentMethod: domain.PaymentMethod{ID: "pm_restart_a", TestScenario: domain.ScenarioSuccess},
		Amount:        49900, Currency: "INR",
	}
	firstAuthorization, err := firstProcessor.Authorize(ctx, authorizationRequest)
	if err != nil {
		t.Fatal(err)
	}
	secondAuthorization, err := secondProcessor.Authorize(ctx, authorizationRequest)
	if err != nil {
		t.Fatal(err)
	}
	if firstAuthorization != secondAuthorization {
		t.Fatalf("authorization IDs changed across restart: before=%#v after=%#v", firstAuthorization, secondAuthorization)
	}
}
