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
	handler := NewHandler(svc, service.NewWebhookService(repository), repository, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))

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
	handler := NewHandler(svc, service.NewWebhookService(repository), repository, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	body := []byte(`{"amount":1000,"currency":"inr","customer_id":"cus_http","surprise":true}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/payment_intents", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

func TestWebhookEndpointSecretIsReturnedOnlyOnCreation(t *testing.T) {
	repository := store.NewMemoryRepository()
	svc := service.NewPaymentService(repository, processor.NewSimulatedProcessor())
	webhookService := service.NewWebhookService(repository)
	handler := NewHandler(svc, webhookService, repository, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))

	createBody := []byte(`{"url":"http://127.0.0.1:9000/webhooks","event_types":["payment_intent.succeeded"]}`)
	createReq := httptest.NewRequest(http.MethodPost, "/v1/webhook_endpoints", bytes.NewReader(createBody))
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	handler.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create endpoint status = %d, body=%s", createRec.Code, createRec.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	secret, ok := created["signing_secret"].(string)
	if !ok || len(secret) == 0 {
		t.Fatalf("creation response did not include signing_secret: %#v", created)
	}
	data, ok := created["data"].(map[string]any)
	if !ok {
		t.Fatalf("creation response missing data: %#v", created)
	}
	id, _ := data["id"].(string)
	if id == "" {
		t.Fatalf("creation response missing endpoint id: %#v", data)
	}

	getReq := httptest.NewRequest(http.MethodGet, "/v1/webhook_endpoints/"+id, nil)
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("get endpoint status = %d, body=%s", getRec.Code, getRec.Body.String())
	}
	if bytes.Contains(getRec.Body.Bytes(), []byte(secret)) {
		t.Fatal("GET endpoint response leaked the signing secret")
	}
}
