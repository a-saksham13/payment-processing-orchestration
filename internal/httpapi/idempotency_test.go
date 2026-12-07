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

func TestCreatePaymentIntentRequestIsReplayed(t *testing.T) {
	repository := store.NewMemoryRepository()
	app := service.NewPaymentService(repository, processor.NewSimulatedProcessor())
	handler := NewHandler(app, service.NewWebhookService(repository), repository, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))

	body := []byte(`{"amount":12500,"currency":"INR","customer_id":"cus_idem"}`)
	first := performIdempotentRequest(handler, http.MethodPost, "/v1/payment_intents", "create-1", body)
	if first.Code != http.StatusCreated {
		t.Fatalf("first status = %d, body=%s", first.Code, first.Body.String())
	}

	second := performIdempotentRequest(handler, http.MethodPost, "/v1/payment_intents", "create-1", body)
	if second.Code != first.Code {
		t.Fatalf("replay status = %d, want %d", second.Code, first.Code)
	}
	if second.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("replay header = %q, want true", second.Header().Get("Idempotency-Replayed"))
	}
	if second.Body.String() != first.Body.String() {
		t.Fatalf("replay body differs:\nfirst:  %s\nsecond: %s", first.Body.String(), second.Body.String())
	}

	var response map[string]any
	if err := json.Unmarshal(first.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response["id"] == nil {
		t.Fatalf("created response is missing id: %v", response)
	}
}

func TestReusingKeyWithDifferentRequestIsRejected(t *testing.T) {
	repository := store.NewMemoryRepository()
	app := service.NewPaymentService(repository, processor.NewSimulatedProcessor())
	handler := NewHandler(app, service.NewWebhookService(repository), repository, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))

	firstBody := []byte(`{"amount":12500,"currency":"INR","customer_id":"cus_idem"}`)
	first := performIdempotentRequest(handler, http.MethodPost, "/v1/payment_intents", "same-key", firstBody)
	if first.Code != http.StatusCreated {
		t.Fatalf("first status = %d, body=%s", first.Code, first.Body.String())
	}

	differentBody := []byte(`{"amount":25000,"currency":"INR","customer_id":"cus_idem"}`)
	second := performIdempotentRequest(handler, http.MethodPost, "/v1/payment_intents", "same-key", differentBody)
	if second.Code != http.StatusConflict {
		t.Fatalf("different request status = %d, want 409; body=%s", second.Code, second.Body.String())
	}
	if !bytes.Contains(second.Body.Bytes(), []byte("idempotency_key_reused")) {
		t.Fatalf("unexpected conflict response: %s", second.Body.String())
	}
}

func TestConfirmReplayDoesNotCreateAnotherAttempt(t *testing.T) {
	repository := store.NewMemoryRepository()
	app := service.NewPaymentService(repository, processor.NewSimulatedProcessor())
	method, err := app.CreatePaymentMethod("cus_confirm", "card", "success")
	if err != nil {
		t.Fatal(err)
	}
	intent, err := app.CreatePaymentIntent(49900, "INR", "cus_confirm", "automatic", "automatic")
	if err != nil {
		t.Fatal(err)
	}
	handler := NewHandler(app, service.NewWebhookService(repository), repository, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	path := "/v1/payment_intents/" + intent.ID + "/confirm"
	body := []byte(`{"payment_method_id":"` + method.ID + `"}`)

	first := performIdempotentRequest(handler, http.MethodPost, path, "confirm-1", body)
	if first.Code != http.StatusOK {
		t.Fatalf("first confirmation status = %d, body=%s", first.Code, first.Body.String())
	}
	second := performIdempotentRequest(handler, http.MethodPost, path, "confirm-1", body)
	if second.Code != http.StatusOK || second.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("unexpected replay: status=%d headers=%v body=%s", second.Code, second.Header(), second.Body.String())
	}

	attempts, err := app.ListAttempts(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 1 {
		t.Fatalf("attempt count = %d, want 1", len(attempts))
	}
}

func performIdempotentRequest(handler http.Handler, method, path, key string, body []byte) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", key)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func TestConcurrentRequestWithSameKeyGetsInProgressResponse(t *testing.T) {
	repository := store.NewMemoryRepository()
	started := make(chan struct{})
	release := make(chan struct{})
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		writeJSON(w, http.StatusCreated, map[string]string{"id": "created-once"})
	})
	handler := idempotencyMiddleware{store: repository}.wrap(next)

	firstResponse := httptest.NewRecorder()
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		request := httptest.NewRequest(http.MethodPost, "/example", bytes.NewReader([]byte(`{"amount":100}`)))
		request.Header.Set("Idempotency-Key", "concurrent-key")
		handler.ServeHTTP(firstResponse, request)
	}()

	<-started
	secondRequest := httptest.NewRequest(http.MethodPost, "/example", bytes.NewReader([]byte(`{"amount":100}`)))
	secondRequest.Header.Set("Idempotency-Key", "concurrent-key")
	secondResponse := httptest.NewRecorder()
	handler.ServeHTTP(secondResponse, secondRequest)
	if secondResponse.Code != http.StatusConflict {
		t.Fatalf("concurrent request status = %d, want 409; body=%s", secondResponse.Code, secondResponse.Body.String())
	}
	if !bytes.Contains(secondResponse.Body.Bytes(), []byte("idempotency_key_in_use")) {
		t.Fatalf("unexpected concurrent response: %s", secondResponse.Body.String())
	}

	close(release)
	<-firstDone
	if firstResponse.Code != http.StatusCreated {
		t.Fatalf("first request status = %d, want 201", firstResponse.Code)
	}

	retry := httptest.NewRecorder()
	retryRequest := httptest.NewRequest(http.MethodPost, "/example", bytes.NewReader([]byte(`{"amount":100}`)))
	retryRequest.Header.Set("Idempotency-Key", "concurrent-key")
	handler.ServeHTTP(retry, retryRequest)
	if retry.Code != http.StatusCreated || retry.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("completed retry was not replayed: status=%d headers=%v body=%s", retry.Code, retry.Header(), retry.Body.String())
	}
}

func TestErrorResponseIsReplayedForSameKey(t *testing.T) {
	repository := store.NewMemoryRepository()
	app := service.NewPaymentService(repository, processor.NewSimulatedProcessor())
	handler := NewHandler(app, service.NewWebhookService(repository), repository, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	body := []byte(`{"amount":1000,"currency":"INR","customer_id":"cus_error","unknown":true}`)

	first := performIdempotentRequest(handler, http.MethodPost, "/v1/payment_intents", "invalid-create", body)
	if first.Code != http.StatusBadRequest {
		t.Fatalf("first status = %d, want 400", first.Code)
	}
	second := performIdempotentRequest(handler, http.MethodPost, "/v1/payment_intents", "invalid-create", body)
	if second.Code != http.StatusBadRequest || second.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("error response was not replayed: status=%d headers=%v body=%s", second.Code, second.Header(), second.Body.String())
	}
	if first.Body.String() != second.Body.String() {
		t.Fatalf("replayed error body differs: first=%s second=%s", first.Body.String(), second.Body.String())
	}
}
