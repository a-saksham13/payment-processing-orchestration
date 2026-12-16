package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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
		{"negative warmup", func(c *config) { c.warmup = -time.Second }},
		{"excessive warmup", func(c *config) { c.warmup = 11 * time.Minute }},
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
	go func() { resultCh <- api.runWorker("test-run", "test-run", 0, "pm_test", cfg, measurementCtx) }()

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

func TestWarmupAndMeasurementAreSeparateAndReportComponentLatencies(t *testing.T) {
	var mu sync.Mutex
	var observedKeys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		mu.Lock()
		observedKeys = append(observedKeys, r.Header.Get("Idempotency-Key"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/payment_intents":
			// Keep the synthetic request slower than the timer's effective
			// resolution on Windows so component-latency assertions are stable.
			time.Sleep(2 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(paymentIntentResponse{ID: "pi_phase", Status: "requires_confirmation"})
		case strings.HasSuffix(r.URL.Path, "/confirm"):
			time.Sleep(2 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(paymentIntentResponse{ID: "pi_phase", Status: "succeeded"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	api := &client{baseURL: server.URL, http: &http.Client{Timeout: time.Second}}
	cfg := config{
		baseURL: server.URL, warmup: 120 * time.Millisecond, duration: 120 * time.Millisecond,
		concurrency: 1, amount: 49900, currency: "INR", timeout: time.Second,
	}
	warmup := runPhase(api, "phase-test-warmup", "phase-test", []string{"pm_phase"}, cfg, cfg.warmup)
	measurement := runPhase(api, "phase-test-measure", "phase-test", []string{"pm_phase"}, cfg, cfg.duration)
	report := buildReport("phase-test", cfg, 25*time.Millisecond, warmup, measurement)

	if report.WarmupSuccessfulPayments == 0 || report.SuccessfulPayments == 0 {
		t.Fatalf("warmup/measurement counts not populated: warmup=%d measurement=%d", report.WarmupSuccessfulPayments, report.SuccessfulPayments)
	}
	if report.WarmupFailedPayments != 0 || report.FailedPayments != 0 {
		t.Fatalf("unexpected phase failures: warmup=%d measurement=%d", report.WarmupFailedPayments, report.FailedPayments)
	}
	if report.SetupDurationSeconds <= 0 || report.WarmupActualDurationSeconds <= 0 || report.ActualDurationSeconds <= 0 {
		t.Fatalf("phase durations were not recorded: %#v", report)
	}
	if report.CreateP50Milliseconds <= 0 || report.ConfirmP50Milliseconds <= 0 {
		t.Fatalf("component latency metrics were not recorded: create=%f confirm=%f", report.CreateP50Milliseconds, report.ConfirmP50Milliseconds)
	}

	mu.Lock()
	defer mu.Unlock()
	var warmupKeys, measurementKeys int
	for _, key := range observedKeys {
		switch {
		case strings.Contains(key, "phase-test-warmup-"):
			warmupKeys++
		case strings.Contains(key, "phase-test-measure-"):
			measurementKeys++
		}
	}
	if warmupKeys == 0 || measurementKeys == 0 {
		t.Fatalf("phase idempotency keys overlapped or were absent: warmup=%d measurement=%d", warmupKeys, measurementKeys)
	}
}

func TestBuildReportUsesMeasurementWindowAndSeparatesDrain(t *testing.T) {
	cfg := config{
		baseURL: "http://127.0.0.1:8080", warmup: 3 * time.Second,
		duration: 10 * time.Second, concurrency: 1,
		amount: 49900, currency: "INR", timeout: 10 * time.Second,
	}
	warmup := phaseResult{
		result:             workerResult{latencies: []time.Duration{100 * time.Millisecond}},
		measurementElapsed: 3 * time.Second,
		drainElapsed:       500 * time.Millisecond,
		totalElapsed:       3500 * time.Millisecond,
	}
	measurement := phaseResult{
		result: workerResult{
			latencies:        []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 300 * time.Millisecond, 400 * time.Millisecond},
			createLatencies:  []time.Duration{20 * time.Millisecond, 30 * time.Millisecond, 40 * time.Millisecond, 50 * time.Millisecond},
			confirmLatencies: []time.Duration{60 * time.Millisecond, 70 * time.Millisecond, 80 * time.Millisecond, 90 * time.Millisecond},
			requests:         8,
		},
		measurementElapsed: 10 * time.Second,
		drainElapsed:       9 * time.Second,
		totalElapsed:       19 * time.Second,
	}

	got := buildReport("test-run", cfg, 250*time.Millisecond, warmup, measurement)
	if got.PaymentsPerSecond != 0.4 {
		t.Fatalf("payments/sec = %f, want 0.4 using the 10-second measurement window", got.PaymentsPerSecond)
	}
	if got.ActualDurationSeconds != 10 || got.DrainDurationSeconds != 9 || got.MeasurementTotalElapsedSeconds != 19 {
		t.Fatalf("measurement/drain/total durations = %f/%f/%f, want 10/9/19", got.ActualDurationSeconds, got.DrainDurationSeconds, got.MeasurementTotalElapsedSeconds)
	}
	if got.TotalElapsedSeconds != 22.75 {
		t.Fatalf("overall elapsed = %f, want 22.75 seconds including setup and warm-up", got.TotalElapsedSeconds)
	}
	if got.CreateP50Milliseconds <= 0 || got.CreateP99Milliseconds <= 0 || got.ConfirmP50Milliseconds <= 0 || got.ConfirmP99Milliseconds <= 0 {
		t.Fatalf("component latency percentiles missing: create=%f/%f confirm=%f/%f", got.CreateP50Milliseconds, got.CreateP99Milliseconds, got.ConfirmP50Milliseconds, got.ConfirmP99Milliseconds)
	}
	if got.P50Milliseconds != 200 || got.P99Milliseconds != 400 {
		t.Fatalf("end-to-end percentiles = P50 %.2fms / P99 %.2fms, want 200ms / 400ms", got.P50Milliseconds, got.P99Milliseconds)
	}
}

func TestRunPhaseReportsWorkflowDrainOutsideMeasurement(t *testing.T) {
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
			time.Sleep(80 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(paymentIntentResponse{ID: "pi_drain", Status: "requires_confirmation"})
		case strings.HasSuffix(r.URL.Path, "/confirm"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(paymentIntentResponse{ID: "pi_drain", Status: "succeeded"})
			close(confirmCompleted)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	api := &client{baseURL: server.URL, http: &http.Client{Timeout: time.Second}}
	cfg := config{baseURL: server.URL, duration: 25 * time.Millisecond, concurrency: 1, amount: 49900, currency: "INR", timeout: time.Second}
	phase := runPhase(api, "drain-test", "drain-test", []string{"pm_drain"}, cfg, cfg.duration)

	select {
	case <-createStarted:
	default:
		t.Fatal("worker did not start a create request")
	}
	select {
	case <-confirmCompleted:
	default:
		t.Fatal("in-flight workflow was not confirmed during drain")
	}
	if len(phase.result.latencies) != 1 || phase.result.errors != 0 {
		t.Fatalf("phase result = %#v, want one completed payment and no failures", phase.result)
	}
	if phase.measurementElapsed < cfg.duration {
		t.Fatalf("measurement elapsed = %s, shorter than configured duration %s", phase.measurementElapsed, cfg.duration)
	}
	if phase.drainElapsed < 40*time.Millisecond {
		t.Fatalf("drain elapsed = %s, want it to include the delayed create response", phase.drainElapsed)
	}
	if phase.totalElapsed < phase.measurementElapsed+40*time.Millisecond {
		t.Fatalf("total elapsed = %s, does not include expected workflow drain", phase.totalElapsed)
	}
}
