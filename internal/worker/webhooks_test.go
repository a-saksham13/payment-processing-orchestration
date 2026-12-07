package worker

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/example/payrail/internal/domain"
	"github.com/example/payrail/internal/service"
	"github.com/example/payrail/internal/store"
	"github.com/example/payrail/internal/webhook"
)

func createOutboxEvent(t *testing.T, repo *store.MemoryRepository, eventType string) domain.OutboxEvent {
	t.Helper()
	now := time.Now().UTC()
	intent := domain.PaymentIntent{
		ID: "pi_worker_test_" + eventType, Object: "payment_intent", CustomerID: "cus_test",
		Amount: 49900, Currency: "INR", Status: domain.StatusRequiresPaymentMethod,
		CaptureMethod: domain.CaptureAutomatic, ConfirmationMethod: domain.ConfirmationAutomatic,
		CreatedAt: now, UpdatedAt: now,
	}
	payload, err := json.Marshal(map[string]any{
		"id": "evt_" + eventType, "object": "event", "type": eventType,
		"data": map[string]any{"object": intent},
	})
	if err != nil {
		t.Fatal(err)
	}
	event := domain.OutboxEvent{
		ID: "evt_" + eventType, Type: eventType, AggregateID: intent.ID,
		Payload: payload, Status: domain.OutboxPending,
		CreatedAt: now, AvailableAt: now,
	}
	if err := repo.CreatePaymentIntentWithEvent(intent, event); err != nil {
		t.Fatal(err)
	}
	return event
}

func createTestEndpoint(t *testing.T, repo *store.MemoryRepository, target string, eventTypes []string) domain.WebhookEndpoint {
	t.Helper()
	endpoint, err := service.NewWebhookService(repo).CreateEndpoint(target, eventTypes)
	if err != nil {
		t.Fatalf("CreateEndpoint() error = %v", err)
	}
	return endpoint
}

func newTestRunner(repo *store.MemoryRepository, maxAttempts int) *WebhookRunner {
	config := DefaultConfig("test-worker")
	config.PollInterval = 5 * time.Millisecond
	config.BatchSize = 10
	config.Concurrency = 3
	config.LeaseDuration = 2 * time.Second
	config.RequestTimeout = time.Second
	config.BaseRetryDelay = time.Millisecond
	config.MaxRetryDelay = 5 * time.Millisecond
	config.MaxAttempts = maxAttempts
	runner, err := NewWebhookRunner(repo, repo, config, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		panic(err)
	}
	return runner
}

func TestWorkerFansOutAndDeliversSignedWebhook(t *testing.T) {
	var received atomic.Int32
	var endpointSecret string
	var expectedBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if string(body) != expectedBody {
			t.Errorf("body mismatch: got %s, want %s", body, expectedBody)
		}
		if r.Header.Get("PayRail-Event-Id") != "evt_payment_intent.succeeded" {
			t.Errorf("unexpected event ID: %q", r.Header.Get("PayRail-Event-Id"))
		}
		if !webhook.VerifySignature(endpointSecret, r.Header.Get(webhook.SignatureHeader), body, 5*time.Minute, time.Now()) {
			t.Errorf("webhook signature did not verify")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		received.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	repo := store.NewMemoryRepository()
	event := createOutboxEvent(t, repo, "payment_intent.succeeded")
	expectedBody = string(event.Payload)
	endpoint := createTestEndpoint(t, repo, server.URL, []string{"payment_intent.succeeded"})
	endpointSecret = endpoint.SigningSecret
	runner := newTestRunner(repo, 3)

	if count, err := runner.ProcessOutboxOnce(context.Background(), "fanout-worker"); err != nil || count != 1 {
		t.Fatalf("ProcessOutboxOnce() = %d, %v", count, err)
	}
	if count, err := runner.ProcessDeliveriesOnce(context.Background(), "delivery-worker"); err != nil || count != 1 {
		t.Fatalf("ProcessDeliveriesOnce() = %d, %v", count, err)
	}
	if received.Load() != 1 {
		t.Fatalf("destination received %d requests, want 1", received.Load())
	}

	deliveries, err := repo.ListWebhookDeliveries(endpoint.ID, 10)
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("ListWebhookDeliveries() = %#v, %v", deliveries, err)
	}
	if deliveries[0].Status != domain.WebhookDeliveryDelivered || deliveries[0].Attempts != 1 {
		t.Fatalf("unexpected delivery state: %#v", deliveries[0])
	}
	attempts, err := repo.ListWebhookDeliveryAttempts(deliveries[0].ID)
	if err != nil || len(attempts) != 1 || attempts[0].HTTPStatus != http.StatusNoContent {
		t.Fatalf("unexpected attempt history: %#v, %v", attempts, err)
	}
}

func TestWorkerRetriesDeadLettersAndSupportsReplay(t *testing.T) {
	var requestCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		count := requestCount.Add(1)
		if count <= 2 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("temporary failure"))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	repo := store.NewMemoryRepository()
	createOutboxEvent(t, repo, "payment_intent.created")
	endpoint := createTestEndpoint(t, repo, server.URL, []string{"payment_intent.created"})
	runner := newTestRunner(repo, 2)
	if _, err := runner.ProcessOutboxOnce(context.Background(), "fanout-worker"); err != nil {
		t.Fatal(err)
	}

	for attempt := 0; attempt < 2; attempt++ {
		if _, err := runner.ProcessDeliveriesOnce(context.Background(), "delivery-worker"); err != nil {
			t.Fatal(err)
		}
		if attempt == 0 {
			time.Sleep(10 * time.Millisecond)
		}
	}

	deliveries, err := repo.ListWebhookDeliveries(endpoint.ID, 10)
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("ListWebhookDeliveries() = %#v, %v", deliveries, err)
	}
	delivery := deliveries[0]
	if delivery.Status != domain.WebhookDeliveryDeadLetter {
		t.Fatalf("delivery status = %q, want dead_letter", delivery.Status)
	}
	attempts, err := repo.ListWebhookDeliveryAttempts(delivery.ID)
	if err != nil || len(attempts) != 2 {
		t.Fatalf("expected two recorded attempts, got %#v, err=%v", attempts, err)
	}

	if err := repo.ReplayWebhookDelivery(delivery.ID, time.Now().UTC()); err != nil {
		t.Fatalf("ReplayWebhookDelivery() error = %v", err)
	}
	if _, err := runner.ProcessDeliveriesOnce(context.Background(), "delivery-worker"); err != nil {
		t.Fatal(err)
	}
	updated, err := repo.GetWebhookDelivery(delivery.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != domain.WebhookDeliveryDelivered || updated.ReplayCount != 1 {
		t.Fatalf("unexpected replay result: %#v", updated)
	}
	attempts, err = repo.ListWebhookDeliveryAttempts(delivery.ID)
	if err != nil || len(attempts) != 3 {
		t.Fatalf("expected replay attempt to be appended, got %#v, err=%v", attempts, err)
	}
}

func TestBackoffIsExponentialAndCapped(t *testing.T) {
	base := 100 * time.Millisecond
	maximum := time.Second
	for attempt := 1; attempt <= 8; attempt++ {
		delay := Backoff(attempt, base, maximum)
		expected := base << (attempt - 1)
		if expected > maximum {
			expected = maximum
		}
		// Backoff applies 0.5x-1.5x jitter around the capped exponential delay.
		minimum := expected / 2
		if delay < minimum || delay > maximum {
			t.Fatalf("Backoff(%d) = %v, want at least %v and no more than %v", attempt, delay, minimum, maximum)
		}
	}
}

func TestOneEventFansOutIndependentlyToMatchingEndpoints(t *testing.T) {
	var successes atomic.Int32
	var failures atomic.Int32
	okServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		successes.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer okServer.Close()
	failServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		failures.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failServer.Close()

	repo := store.NewMemoryRepository()
	createOutboxEvent(t, repo, "payment_intent.succeeded")
	okEndpoint := createTestEndpoint(t, repo, okServer.URL, []string{"payment_intent.succeeded"})
	failEndpoint := createTestEndpoint(t, repo, failServer.URL, []string{"payment_intent.succeeded"})
	// This endpoint is enabled but not subscribed and must not receive a delivery.
	_ = createTestEndpoint(t, repo, okServer.URL, []string{"payment_intent.created"})
	runner := newTestRunner(repo, 1)
	if _, err := runner.ProcessOutboxOnce(context.Background(), "fanout-worker"); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.ProcessDeliveriesOnce(context.Background(), "delivery-worker"); err != nil {
		t.Fatal(err)
	}
	if successes.Load() != 1 || failures.Load() != 1 {
		t.Fatalf("unexpected deliveries: successes=%d failures=%d", successes.Load(), failures.Load())
	}
	okDeliveries, err := repo.ListWebhookDeliveries(okEndpoint.ID, 10)
	if err != nil || len(okDeliveries) != 1 || okDeliveries[0].Status != domain.WebhookDeliveryDelivered {
		t.Fatalf("successful endpoint delivery = %#v, %v", okDeliveries, err)
	}
	failedDeliveries, err := repo.ListWebhookDeliveries(failEndpoint.ID, 10)
	if err != nil || len(failedDeliveries) != 1 || failedDeliveries[0].Status != domain.WebhookDeliveryDeadLetter {
		t.Fatalf("failing endpoint delivery = %#v, %v", failedDeliveries, err)
	}
}

func TestTwoWorkersCannotClaimSameOutboxEventAtOnce(t *testing.T) {
	repo := store.NewMemoryRepository()
	createOutboxEvent(t, repo, "payment_intent.created")
	var total atomic.Int32
	var wg sync.WaitGroup
	for _, workerID := range []string{"worker-a", "worker-b"} {
		workerID := workerID
		wg.Add(1)
		go func() {
			defer wg.Done()
			claimed, err := repo.ClaimOutboxEvents(workerID, 1, time.Minute, time.Now().UTC())
			if err != nil {
				t.Errorf("ClaimOutboxEvents(%s): %v", workerID, err)
				return
			}
			total.Add(int32(len(claimed)))
		}()
	}
	wg.Wait()
	if total.Load() != 1 {
		t.Fatalf("total concurrent claims = %d, want exactly 1", total.Load())
	}
}
