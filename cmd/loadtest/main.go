// Command loadtest runs a repeatable, bounded end-to-end payment API load test.
// It creates one simulated payment method per worker, then repeatedly creates
// and confirms automatic-capture PaymentIntents until the configured duration
// expires. It is intended for local learning and benchmarking only.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

type config struct {
	baseURL     string
	duration    time.Duration
	concurrency int
	amount      int64
	currency    string
	timeout     time.Duration
	jsonOutput  string
}

type paymentMethodResponse struct {
	ID string `json:"id"`
}

type paymentIntentResponse struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

type workerResult struct {
	latencies []time.Duration
	requests  uint64
	errors    uint64
	sample    string
}

type report struct {
	RunID                 string    `json:"run_id"`
	BaseURL               string    `json:"base_url"`
	GoVersion             string    `json:"go_version"`
	CPUs                  int       `json:"cpus"`
	Concurrency           int       `json:"concurrency"`
	ConfiguredDuration    string    `json:"configured_duration"`
	ActualDurationSeconds float64   `json:"actual_duration_seconds"` // Measurement window, excluding drain.
	DrainDurationSeconds  float64   `json:"drain_duration_seconds"`
	TotalElapsedSeconds   float64   `json:"total_elapsed_seconds"`
	AmountMinor           int64     `json:"amount_minor"`
	Currency              string    `json:"currency"`
	SuccessfulPayments    int       `json:"successful_payments"`
	FailedPayments        uint64    `json:"failed_payments"`
	HTTPRequests          uint64    `json:"http_requests"`
	PaymentsPerSecond     float64   `json:"payments_per_second"`
	HTTPRequestsPerSecond float64   `json:"http_requests_per_second"`
	P50Milliseconds       float64   `json:"p50_ms"`
	P95Milliseconds       float64   `json:"p95_ms"`
	P99Milliseconds       float64   `json:"p99_ms"`
	MinMilliseconds       float64   `json:"min_ms"`
	MaxMilliseconds       float64   `json:"max_ms"`
	ErrorSample           string    `json:"error_sample,omitempty"`
	GeneratedAt           time.Time `json:"generated_at"`
}

type client struct {
	baseURL string
	http    *http.Client
}

func main() {
	cfg := parseFlags()
	if err := validateConfig(cfg); err != nil {
		fmt.Fprintln(os.Stderr, "configuration error:", err)
		os.Exit(2)
	}

	runID, err := newRunID()
	if err != nil {
		fmt.Fprintln(os.Stderr, "could not generate benchmark run ID:", err)
		os.Exit(1)
	}
	api := &client{
		baseURL: strings.TrimRight(cfg.baseURL, "/"),
		http:    &http.Client{Timeout: cfg.timeout},
	}

	results := make(chan workerResult, cfg.concurrency)
	ready := sync.WaitGroup{}
	ready.Add(cfg.concurrency)
	start := make(chan struct{})
	var runContext context.Context

	for workerID := 0; workerID < cfg.concurrency; workerID++ {
		go func(workerID int) {
			methodID, err := api.createPaymentMethod(context.Background(), runID, workerID)
			if err != nil {
				results <- workerResult{errors: 1, sample: "worker setup: " + err.Error()}
				ready.Done()
				return
			}
			ready.Done()
			<-start
			results <- api.runWorker(runID, workerID, methodID, cfg, runContext)
		}(workerID)
	}

	ready.Wait()
	started := time.Now()
	var cancel context.CancelFunc
	runContext, cancel = context.WithTimeout(context.Background(), cfg.duration)
	close(start)

	// Stop scheduling new payments exactly at the measurement deadline, but
	// let each payment workflow already in progress finish with its own bounded
	// context before gathering the final results.
	<-runContext.Done()
	measurementElapsed := time.Since(started)
	combined := workerResult{}
	for i := 0; i < cfg.concurrency; i++ {
		result := <-results
		combined.latencies = append(combined.latencies, result.latencies...)
		combined.requests += result.requests
		combined.errors += result.errors
		if combined.sample == "" && result.sample != "" {
			combined.sample = result.sample
		}
	}
	cancel()
	totalElapsed := time.Since(started)
	if measurementElapsed <= 0 {
		measurementElapsed = cfg.duration
	}
	drainElapsed := totalElapsed - measurementElapsed
	if drainElapsed < 0 {
		drainElapsed = 0
	}

	generated := buildReport(runID, cfg, combined, measurementElapsed, drainElapsed, totalElapsed)
	printReport(generated)
	if cfg.jsonOutput != "" {
		if err := writeJSON(cfg.jsonOutput, generated); err != nil {
			fmt.Fprintln(os.Stderr, "could not write JSON report:", err)
			os.Exit(1)
		}
	}
	if generated.SuccessfulPayments == 0 || generated.FailedPayments > 0 {
		os.Exit(1)
	}
}

func newRunID() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func parseFlags() config {
	var cfg config
	flag.StringVar(&cfg.baseURL, "base-url", "http://127.0.0.1:8080", "PayRail API base URL")
	flag.DurationVar(&cfg.duration, "duration", 15*time.Second, "measurement duration")
	flag.IntVar(&cfg.concurrency, "concurrency", 8, "number of concurrent payment workers")
	flag.Int64Var(&cfg.amount, "amount", 49900, "payment amount in currency minor units")
	flag.StringVar(&cfg.currency, "currency", "INR", "three-letter currency code")
	flag.DurationVar(&cfg.timeout, "request-timeout", 10*time.Second, "HTTP timeout per API request")
	flag.StringVar(&cfg.jsonOutput, "json", "", "optional path for a machine-readable JSON report")
	flag.Parse()
	return cfg
}

func validateConfig(cfg config) error {
	if strings.TrimSpace(cfg.baseURL) == "" {
		return errors.New("base-url is required")
	}
	if cfg.duration <= 0 {
		return errors.New("duration must be positive")
	}
	if cfg.concurrency <= 0 || cfg.concurrency > 500 {
		return errors.New("concurrency must be between 1 and 500")
	}
	if cfg.amount <= 0 {
		return errors.New("amount must be positive")
	}
	if len(strings.TrimSpace(cfg.currency)) != 3 {
		return errors.New("currency must be a three-letter code")
	}
	if cfg.timeout <= 0 {
		return errors.New("request-timeout must be positive")
	}
	return nil
}

func (c *client) createPaymentMethod(ctx context.Context, runID string, workerID int) (string, error) {
	body := map[string]any{
		"customer_id":   fmt.Sprintf("loadtest-%s-customer-%d", runID, workerID),
		"type":          "card",
		"test_scenario": "success",
	}
	var response paymentMethodResponse
	if err := c.postJSON(ctx, "/v1/payment_methods", "", body, &response); err != nil {
		return "", err
	}
	if response.ID == "" {
		return "", errors.New("payment method response did not contain an id")
	}
	return response.ID, nil
}

func (c *client) runWorker(runID string, workerID int, paymentMethodID string, cfg config, ctx context.Context) workerResult {
	result := workerResult{}
	customerID := fmt.Sprintf("loadtest-%s-customer-%d", runID, workerID)
	for sequence := 1; ; sequence++ {
		if ctx.Err() != nil {
			return result
		}
		started := time.Now()
		prefix := fmt.Sprintf("loadtest-%s-w%d-%d", runID, workerID, sequence)
		// The measurement context is used only to decide whether another
		// workflow may begin. Once started, create + confirm use an independent
		// deadline so cancellation at the measurement boundary cannot strand
		// a PaymentIntent between the two API calls.
		workflowCtx, cancelWorkflow := context.WithTimeout(context.Background(), 2*cfg.timeout)

		var intent paymentIntentResponse
		createBody := map[string]any{
			"amount":              cfg.amount,
			"currency":            strings.ToUpper(cfg.currency),
			"customer_id":         customerID,
			"capture_method":      "automatic",
			"confirmation_method": "automatic",
		}
		result.requests++
		if err := c.postJSON(workflowCtx, "/v1/payment_intents", prefix+"-create", createBody, &intent); err != nil {
			cancelWorkflow()
			result.errors++
			if result.sample == "" {
				result.sample = err.Error()
			}
			continue
		}
		if intent.ID == "" {
			cancelWorkflow()
			result.errors++
			if result.sample == "" {
				result.sample = "create PaymentIntent response did not contain an id"
			}
			continue
		}

		var confirmed paymentIntentResponse
		confirmBody := map[string]string{"payment_method_id": paymentMethodID}
		result.requests++
		path := "/v1/payment_intents/" + intent.ID + "/confirm"
		if err := c.postJSON(workflowCtx, path, prefix+"-confirm", confirmBody, &confirmed); err != nil {
			cancelWorkflow()
			result.errors++
			if result.sample == "" {
				result.sample = err.Error()
			}
			continue
		}
		if confirmed.Status != "succeeded" {
			cancelWorkflow()
			result.errors++
			if result.sample == "" {
				result.sample = fmt.Sprintf("payment %s ended in status %q", intent.ID, confirmed.Status)
			}
			continue
		}
		cancelWorkflow()
		result.latencies = append(result.latencies, time.Since(started))
	}
}

func (c *client) postJSON(ctx context.Context, path, idempotencyKey string, body, target any) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("encode request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(encoded))
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	if idempotencyKey != "" {
		request.Header.Set("Idempotency-Key", idempotencyKey)
	}
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("POST %s: %w", path, err)
	}
	defer response.Body.Close()
	responseBody, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if readErr != nil {
		return fmt.Errorf("read response from %s: %w", path, readErr)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("POST %s returned HTTP %d: %s", path, response.StatusCode, strings.TrimSpace(string(responseBody)))
	}
	if target != nil {
		if err := json.Unmarshal(responseBody, target); err != nil {
			return fmt.Errorf("decode response from %s: %w", path, err)
		}
	}
	return nil
}

func buildReport(runID string, cfg config, result workerResult, measurementElapsed, drainElapsed, totalElapsed time.Duration) report {
	latencies := append([]time.Duration(nil), result.latencies...)
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	successful := len(latencies)
	seconds := measurementElapsed.Seconds()
	if seconds <= 0 {
		seconds = 1
	}
	out := report{
		RunID: runID, BaseURL: cfg.baseURL, GoVersion: runtime.Version(), CPUs: runtime.NumCPU(),
		Concurrency: cfg.concurrency, ConfiguredDuration: cfg.duration.String(),
		ActualDurationSeconds: seconds, DrainDurationSeconds: drainElapsed.Seconds(),
		TotalElapsedSeconds: totalElapsed.Seconds(), AmountMinor: cfg.amount,
		Currency: strings.ToUpper(cfg.currency), SuccessfulPayments: successful,
		FailedPayments: result.errors, HTTPRequests: result.requests,
		PaymentsPerSecond:     float64(successful) / seconds,
		HTTPRequestsPerSecond: float64(result.requests) / seconds,
		ErrorSample:           result.sample, GeneratedAt: time.Now().UTC(),
	}
	if successful > 0 {
		out.MinMilliseconds = float64(latencies[0]) / float64(time.Millisecond)
		out.MaxMilliseconds = float64(latencies[len(latencies)-1]) / float64(time.Millisecond)
		out.P50Milliseconds = percentile(latencies, 0.50)
		out.P95Milliseconds = percentile(latencies, 0.95)
		out.P99Milliseconds = percentile(latencies, 0.99)
	}
	return out
}

func percentile(sorted []time.Duration, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	index := int(p*float64(len(sorted))+0.999999) - 1
	if index < 0 {
		index = 0
	}
	if index >= len(sorted) {
		index = len(sorted) - 1
	}
	return float64(sorted[index]) / float64(time.Millisecond)
}

func printReport(r report) {
	fmt.Println("PayRail end-to-end payment load test")
	fmt.Printf("Run ID:                 %s\n", r.RunID)
	fmt.Printf("Target:                 %s\n", r.BaseURL)
	fmt.Printf("Go / CPUs:              %s / %d\n", r.GoVersion, r.CPUs)
	fmt.Printf("Concurrency:            %d\n", r.Concurrency)
	fmt.Printf("Duration:               %s (measured %.2fs; drain %.2fs; total %.2fs)\n", r.ConfiguredDuration, r.ActualDurationSeconds, r.DrainDurationSeconds, r.TotalElapsedSeconds)
	fmt.Printf("Amount:                 %d %s minor units\n", r.AmountMinor, r.Currency)
	fmt.Printf("Successful payments:    %d\n", r.SuccessfulPayments)
	fmt.Printf("Failed payments:        %d\n", r.FailedPayments)
	fmt.Printf("HTTP requests:          %d\n", r.HTTPRequests)
	fmt.Printf("Payments / second:       %.2f\n", r.PaymentsPerSecond)
	fmt.Printf("HTTP requests / second:  %.2f\n", r.HTTPRequestsPerSecond)
	fmt.Printf("Latency P50 / P95 / P99: %.2f / %.2f / %.2f ms\n", r.P50Milliseconds, r.P95Milliseconds, r.P99Milliseconds)
	fmt.Printf("Latency min / max:      %.2f / %.2f ms\n", r.MinMilliseconds, r.MaxMilliseconds)
	if r.ErrorSample != "" {
		fmt.Printf("First error:             %s\n", r.ErrorSample)
	}
}

func writeJSON(path string, value any) error {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(encoded, '\n'), 0o644)
}
