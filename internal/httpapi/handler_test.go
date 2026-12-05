package httpapi

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/example/payrail/internal/processor"
	"github.com/example/payrail/internal/service"
	"github.com/example/payrail/internal/store"
)

func TestCreatePaymentMethodThenPaymentIntent(t *testing.T) {
	repository := store.NewMemoryRepository()
	svc := service.NewPaymentService(repository, processor.NewSimulatedProcessor())
	handler := NewHandler(svc, repository, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))

	methodBody := []byte(`{"customer_id":"cus_http","type":"card","test_scenario":"success"}`)
	methodReq := httptest.NewRequest(http.MethodPost, "/v1/payment_methods", bytes.NewReader(methodBody))
	methodReq.Header.Set("Content-Type", "application/json")
	methodRec := httptest.NewRecorder()
	handler.ServeHTTP(methodRec, methodReq)
	if methodRec.Code != http.StatusCreated {
		t.Fatalf("create method status = %d, body=%s", methodRec.Code, methodRec.Body.String())
	}
	var method map[string]any
	if err := json.Unmarshal(methodRec.Body.Bytes(), &method); err != nil {
		t.Fatal(err)
	}

	intentBody := []byte(`{"amount":12500,"currency":"inr","customer_id":"cus_http","capture_method":"automatic"}`)
	intentReq := httptest.NewRequest(http.MethodPost, "/v1/payment_intents", bytes.NewReader(intentBody))
	intentReq.Header.Set("Content-Type", "application/json")
	intentRec := httptest.NewRecorder()
	handler.ServeHTTP(intentRec, intentReq)
	if intentRec.Code != http.StatusCreated {
		t.Fatalf("create intent status = %d, body=%s", intentRec.Code, intentRec.Body.String())
	}
}

func TestRejectsUnknownJSONFields(t *testing.T) {
	repository := store.NewMemoryRepository()
	svc := service.NewPaymentService(repository, processor.NewSimulatedProcessor())
	handler := NewHandler(svc, repository, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	body := []byte(`{"amount":1000,"currency":"inr","customer_id":"cus_http","surprise":true}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/payment_intents", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}
