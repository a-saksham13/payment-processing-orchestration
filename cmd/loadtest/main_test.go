package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPercentileUsesNearestRank(t *testing.T) {
	values := []time.Duration{
		1 * time.Millisecond,
		2 * time.Millisecond,
		3 * time.Millisecond,
		4 * time.Millisecond,
		5 * time.Millisecond,
	}

	if got := percentile(values, 0.50); got != 3 {
		t.Fatalf("P50 = %.2fms, want 3ms", got)
	}
	if got := percentile(values, 0.95); got != 5 {
		t.Fatalf("P95 = %.2fms, want 5ms", got)
	}
	if got := percentile(values, 0.99); got != 5 {
		t.Fatalf("P99 = %.2fms, want 5ms", got)
	}
}

func TestPercentileEmptyInputIsZero(t *testing.T) {
	if got := percentile(nil, 0.95); got != 0 {
		t.Fatalf("percentile(nil) = %.2f, want 0", got)
	}
}

func TestValidateConfigRejectsInvalidBounds(t *testing.T) {
	base := config{
		baseURL:     "http://127.0.0.1:8080",
		duration:    time.Second,
		concurrency: 4,
		amount:      49900,
		currency:    "INR",
		timeout:     5 * time.Second,
	}

	cases := []struct {
		name string
		edit func(*config)
	}{
		{"zero duration", func(c *config) { c.duration = 0 }},
		{"zero concurrency", func(c *config) { c.concurrency = 0 }},
		{"excessive concurrency", func(c *config) { c.concurrency = 501 }},
		{"non-positive amount", func(c *config) { c.amount = 0 }},
		{"invalid currency", func(c *config) { c.currency = "US" }},
		{"zero timeout", func(c *config) { c.timeout = 0 }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.edit(&cfg)
			if err := validateConfig(cfg); err == nil {
				t.Fatal("validateConfig() expected an error")
			}
		})
	}
}

func TestRunWorkerFinishesStartedPaymentAfterMeasurementDeadline(t *testing.T) {
	createStarted := make(chan struct{})
	confirmCompleted := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		switch {
		case r.URL.Path == "/v1/payment_intents":
			close(createStarted)
			time.Sleep(60 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(paymentIntentResponse{ID: "pi_inflight", Status: "requires_confirmation"})
		case strings.HasSuffix(r.URL.Path, "/confirm"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(paymentIntentResponse{ID: "pi_inflight", Status: "succeeded"})
			close(confirmCompleted)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	api := &client{baseURL: server.URL, http: &http.Client{Timeout: time.Second}}
	cfg := config{
		baseURL: server.URL, duration: 20 * time.Millisecond, concurrency: 1,
		amount: 49900, currency: "INR", timeout: time.Second,
	}
	measurementCtx, cancelMeasurement := context.WithCancel(context.Background())
	resultCh := make(chan workerResult, 1)
	go func() { resultCh <- api.runWorker("test-run", 0, "pm_test", cfg, measurementCtx) }()

	select {
	case <-createStarted:
	case <-time.After(time.Second):
		t.Fatal("worker did not start the create request")
	}
	// Simulate the benchmark measurement deadline while create is still active.
	cancelMeasurement()

	select {
	case <-confirmCompleted:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not confirm the in-flight PaymentIntent after cancellation")
	}
	result := <-resultCh
	if len(result.latencies) != 1 || result.errors != 0 || result.requests != 2 {
		t.Fatalf("in-flight workflow result = %#v, want one success, zero failures and two requests", result)
	}
}
