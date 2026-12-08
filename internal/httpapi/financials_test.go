package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/example/payrail/internal/domain"
	"github.com/example/payrail/internal/processor"
	"github.com/example/payrail/internal/service"
	"github.com/example/payrail/internal/store"
)

func TestFinancialHTTPFlow(t *testing.T) {
	repo := store.NewMemoryRepository()
	proc := processor.NewSimulatedProcessor()
	payments := service.NewPaymentService(repo, proc, 290)
	financials := service.NewFinancialService(repo, proc)
	handler := NewHandler(payments, service.NewWebhookService(repo), repo,
		slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), financials)

	method, err := payments.CreatePaymentMethod("cus_api_fin", domain.PaymentMethodCard, domain.ScenarioSuccess)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := payments.CreatePaymentIntent(49900, "INR", "cus_api_fin", domain.CaptureAutomatic, domain.ConfirmationAutomatic)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := payments.Confirm(context.Background(), intent.ID, method.ID); err != nil {
		t.Fatal(err)
	}

	captureResponse := performJSONRequest(handler, http.MethodGet, "/v1/payment_intents/"+intent.ID+"/capture", nil)
	if captureResponse.Code != http.StatusOK {
		t.Fatalf("capture retrieval status=%d body=%s", captureResponse.Code, captureResponse.Body.String())
	}
	var capture domain.Capture
	if err := json.Unmarshal(captureResponse.Body.Bytes(), &capture); err != nil {
		t.Fatal(err)
	}
	if capture.Amount != 49900 || capture.FeeAmount != 1447 || capture.NetAmount != 48453 {
		t.Fatalf("unexpected capture record: %#v", capture)
	}

	refundBody := []byte(`{"payment_intent_id":"` + intent.ID + `","amount":10000,"reason":"requested_by_customer"}`)
	refundResponse := performJSONRequest(handler, http.MethodPost, "/v1/refunds", refundBody)
	if refundResponse.Code != http.StatusCreated {
		t.Fatalf("refund status=%d body=%s", refundResponse.Code, refundResponse.Body.String())
	}
	var refund domain.Refund
	if err := json.Unmarshal(refundResponse.Body.Bytes(), &refund); err != nil {
		t.Fatal(err)
	}
	if refund.Status != domain.RefundSucceeded {
		t.Fatalf("refund status=%q", refund.Status)
	}

	balanceResponse := performJSONRequest(handler, http.MethodGet, "/v1/balance?currency=INR", nil)
	if balanceResponse.Code != http.StatusOK {
		t.Fatalf("balance status=%d body=%s", balanceResponse.Code, balanceResponse.Body.String())
	}
	var balance domain.Balance
	if err := json.Unmarshal(balanceResponse.Body.Bytes(), &balance); err != nil {
		t.Fatal(err)
	}
	if balance.Pending != 38453 {
		t.Fatalf("pending=%d, want 38453", balance.Pending)
	}

	settlementResponse := performJSONRequest(handler, http.MethodPost, "/v1/settlement_batches", []byte(`{"currency":"INR"}`))
	if settlementResponse.Code != http.StatusCreated {
		t.Fatalf("settlement status=%d body=%s", settlementResponse.Code, settlementResponse.Body.String())
	}
	var batch domain.SettlementBatch
	if err := json.Unmarshal(settlementResponse.Body.Bytes(), &batch); err != nil {
		t.Fatal(err)
	}

	payoutResponse := performJSONRequest(handler, http.MethodPost, "/v1/payouts", []byte(`{"currency":"INR","amount":10000,"destination":"bank_demo"}`))
	if payoutResponse.Code != http.StatusCreated {
		t.Fatalf("payout status=%d body=%s", payoutResponse.Code, payoutResponse.Body.String())
	}
	var payout domain.Payout
	if err := json.Unmarshal(payoutResponse.Body.Bytes(), &payout); err != nil {
		t.Fatal(err)
	}
	paidResponse := performJSONRequest(handler, http.MethodPost, "/v1/payouts/"+payout.ID+"/mark_paid", []byte(`{}`))
	if paidResponse.Code != http.StatusOK {
		t.Fatalf("mark paid status=%d body=%s", paidResponse.Code, paidResponse.Body.String())
	}
}

func performJSONRequest(handler http.Handler, method, path string, body []byte) *httptest.ResponseRecorder {
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		reader = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}
