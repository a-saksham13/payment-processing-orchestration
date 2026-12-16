// Command loadtest runs a repeatable, bounded end-to-end payment API load test.
// It creates one simulated payment method per worker, optionally runs a
// discarded warm-up phase, then repeatedly creates and confirms automatic-
// capture PaymentIntents during the measured phase. It is intended for local
// learning and benchmarking only.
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
	warmup      time.Duration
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
	latencies        []time.Duration
	createLatencies  []time.Duration
	confirmLatencies []time.Duration
	requests         uint64
	errors           uint64
	sample           string
}

type phaseResult struct {
	result             workerResult
	measurementElapsed time.Duration
	drainElapsed       time.Duration
	totalElapsed       time.Duration
}

type report struct {
	RunID                          string    `json:"run_id"`
	BaseURL                        string    `json:"base_url"`
	GoVersion                      string    `json:"go_version"`
	CPUs                           int       `json:"cpus"`
	Concurrency                    int       `json:"concurrency"`
	SetupDurationSeconds           float64   `json:"setup_duration_seconds"`
	ConfiguredWarmup               string    `json:"configured_warmup"`
	WarmupActualDurationSeconds    float64   `json:"warmup_actual_duration_seconds"`
	WarmupDrainDurationSeconds     float64   `json:"warmup_drain_duration_seconds"`
	WarmupSuccessfulPayments       int       `json:"warmup_successful_payments"`
	WarmupFailedPayments           uint64    `json:"warmup_failed_payments"`
	ConfiguredDuration             string    `json:"configured_duration"`
	ActualDurationSeconds          float64   `json:"actual_duration_seconds"` // Measurement window, excluding drain.
	DrainDurationSeconds           float64   `json:"drain_duration_seconds"`
	MeasurementTotalElapsedSeconds float64   `json:"measurement_total_elapsed_seconds"`
	TotalElapsedSeconds            float64   `json:"total_elapsed_seconds"` // Complete invocation, including setup and warm-up phases.
	AmountMinor                    int64     `json:"amount_minor"`
	Currency                       string    `json:"currency"`
	SuccessfulPayments             int       `json:"successful_payments"`
	FailedPayments                 uint64    `json:"failed_payments"`
	HTTPRequests                   uint64    `json:"http_requests"`
	PaymentsPerSecond              float64   `json:"payments_per_second"`
	HTTPRequestsPerSecond          float64   `json:"http_requests_per_second"`
	P50Milliseconds                float64   `json:"p50_ms"`
	P95Milliseconds                float64   `json:"p95_ms"`
	P99Milliseconds                float64   `json:"p99_ms"`
	MinMilliseconds                float64   `json:"min_ms"`
	MaxMilliseconds                float64   `json:"max_ms"`
	CreateP50Milliseconds          float64   `json:"create_p50_ms"`
	CreateP95Milliseconds          float64   `json:"create_p95_ms"`
	CreateP99Milliseconds          float64   `json:"create_p99_ms"`
	ConfirmP50Milliseconds         float64   `json:"confirm_p50_ms"`
	ConfirmP95Milliseconds         float64   `json:"confirm_p95_ms"`
	ConfirmP99Milliseconds         float64   `json:"confirm_p99_ms"`
	ErrorSample                    string    `json:"error_sample,omitempty"`
	GeneratedAt                    time.Time `json:"generated_at"`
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

	// Provision worker PaymentMethods before warm-up so setup work is not
	// accidentally included in either the warm-up or measurement statistics.
	setupStarted := time.Now()
	paymentMethods := make([]string, cfg.concurrency)
	for workerID := 0; workerID < cfg.concurrency; workerID++ {
		setupCtx, cancelSetup := context.WithTimeout(context.Background(), cfg.timeout)
		methodID, setupErr := api.createPaymentMethod(setupCtx, runID, workerID)
		cancelSetup()
		if setupErr != nil {
			fmt.Fprintf(os.Stderr, "worker %d setup failed: %v\n", workerID, setupErr)
			os.Exit(1)
		}
		paymentMethods[workerID] = methodID
	}
	setupElapsed := time.Since(setupStarted)

	warmup := phaseResult{}
	if cfg.warmup > 0 {
		// A distinct phase run ID prevents idempotency keys from the warm-up
		// phase being replayed during the measured phase.
		warmup = runPhase(api, runID+"-warmup", runID, paymentMethods, cfg, cfg.warmup)
	}
	measurement := runPhase(api, runID+"-measure", runID, paymentMethods, cfg, cfg.duration)

	generated := buildReport(runID, cfg, setupElapsed, warmup, measurement)
	printReport(generated)
	if cfg.jsonOutput != "" {
		if err := writeJSON(cfg.jsonOutput, generated); err != nil {
			fmt.Fprintln(os.Stderr, "could not write JSON report:", err)
			os.Exit(1)
		}
	}
	if generated.SuccessfulPayments == 0 || generated.FailedPayments > 0 || generated.WarmupFailedPayments > 0 {
		os.Exit(1)
	}
}

// runPhase starts a synchronized set of workers, measures for duration, and
// then waits for workflows already in progress to finish under their own
// bounded contexts. The returned measurement excludes setup and drain time.
func runPhase(api *client, phaseRunID, customerRunID string, paymentMethods []string, cfg config, duration time.Duration) phaseResult {
	results := make(chan workerResult, len(paymentMethods))
	ready := sync.WaitGroup{}
	ready.Add(len(paymentMethods))
	start := make(chan struct{})
	// Assign the phase context only after every worker is ready. Closing start
	// then publishes the context to the waiting workers and starts the timer
	// immediately before the measured window begins.
	var ctx context.Context
	var cancel context.CancelFunc

	for workerID, paymentMethodID := range paymentMethods {
		go func(workerID int, methodID string) {
			ready.Done()
			<-start
			results <- api.runWorker(phaseRunID, customerRunID, workerID, methodID, cfg, ctx)
		}(workerID, paymentMethodID)
	}
	ready.Wait()
	ctx, cancel = context.WithTimeout(context.Background(), duration)
	defer cancel()
	started := time.Now()
	close(start)
	<-ctx.Done()
	measurementElapsed := time.Since(started)

	combined := workerResult{}
	for i := 0; i < len(paymentMethods); i++ {
		result := <-results
		combined.latencies = append(combined.latencies, result.latencies...)
		combined.createLatencies = append(combined.createLatencies, result.createLatencies...)
		combined.confirmLatencies = append(combined.confirmLatencies, result.confirmLatencies...)
		combined.requests += result.requests
		combined.errors += result.errors
		if combined.sample == "" && result.sample != "" {
			combined.sample = result.sample
		}
	}
	totalElapsed := time.Since(started)
	drainElapsed := totalElapsed - measurementElapsed
	if drainElapsed < 0 {
		drainElapsed = 0
	}
	return phaseResult{
		result: combined, measurementElapsed: measurementElapsed,
		drainElapsed: drainElapsed, totalElapsed: totalElapsed,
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
	flag.DurationVar(&cfg.warmup, "warmup", 0, "optional warm-up duration, excluded from measurements")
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
	if cfg.warmup < 0 || cfg.warmup > 10*time.Minute {
		return errors.New("warmup must be between 0 and 10 minutes")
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

func (c *client) runWorker(runID, customerRunID string, workerID int, paymentMethodID string, cfg config, ctx context.Context) workerResult {
	result := workerResult{}
	customerID := fmt.Sprintf("loadtest-%s-customer-%d", customerRunID, workerID)
	for sequence := 1; ; sequence++ {
		if ctx.Err() != nil {
			return result
		}
		started := time.Now()
		prefix := fmt.Sprintf("loadtest-%s-w%d-%d", runID, workerID, sequence)
		// The phase context only decides whether another workflow may begin.
		// Each create/confirm pair receives a separate bounded context so a phase
		// deadline cannot strand a PaymentIntent between its two API calls.
		workflowCtx, cancelWorkflow := context.WithTimeout(context.Background(), 2*cfg.timeout)

		var intent paymentIntentResponse
		createBody := map[string]any{
			"amount":              cfg.amount,
			"currency":            strings.ToUpper(cfg.currency),
			"customer_id":         customerID,
			"capture_method":      "automatic",
			"confirmation_method": "automatic",
		}
		createStarted := time.Now()
		result.requests++
		if err := c.postJSON(workflowCtx, "/v1/payment_intents", prefix+"-create", createBody, &intent); err != nil {
			result.createLatencies = append(result.createLatencies, time.Since(createStarted))
			cancelWorkflow()
			result.errors++
			if result.sample == "" {
				result.sample = err.Error()
			}
			continue
		}
		result.createLatencies = append(result.createLatencies, time.Since(createStarted))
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
		confirmStarted := time.Now()
		result.requests++
		path := "/v1/payment_intents/" + intent.ID + "/confirm"
		if err := c.postJSON(workflowCtx, path, prefix+"-confirm", confirmBody, &confirmed); err != nil {
			result.confirmLatencies = append(result.confirmLatencies, time.Since(confirmStarted))
			cancelWorkflow()
			result.errors++
			if result.sample == "" {
				result.sample = err.Error()
			}
			continue
		}
		result.confirmLatencies = append(result.confirmLatencies, time.Since(confirmStarted))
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

func buildReport(runID string, cfg config, setupElapsed time.Duration, warmup, measurement phaseResult) report {
	latencies := append([]time.Duration(nil), measurement.result.latencies...)
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	createLatencies := append([]time.Duration(nil), measurement.result.createLatencies...)
	sort.Slice(createLatencies, func(i, j int) bool { return createLatencies[i] < createLatencies[j] })
	confirmLatencies := append([]time.Duration(nil), measurement.result.confirmLatencies...)
	sort.Slice(confirmLatencies, func(i, j int) bool { return confirmLatencies[i] < confirmLatencies[j] })
	successful := len(latencies)
	seconds := measurement.measurementElapsed.Seconds()
	if seconds <= 0 {
		seconds = 1
	}
	out := report{
		RunID: runID, BaseURL: cfg.baseURL, GoVersion: runtime.Version(), CPUs: runtime.NumCPU(),
		Concurrency: cfg.concurrency, SetupDurationSeconds: setupElapsed.Seconds(),
		ConfiguredWarmup: cfg.warmup.String(), WarmupActualDurationSeconds: warmup.measurementElapsed.Seconds(),
		WarmupDrainDurationSeconds: warmup.drainElapsed.Seconds(),
		WarmupSuccessfulPayments:   len(warmup.result.latencies), WarmupFailedPayments: warmup.result.errors,
		ConfiguredDuration: cfg.duration.String(), ActualDurationSeconds: seconds,
		DrainDurationSeconds:           measurement.drainElapsed.Seconds(),
		MeasurementTotalElapsedSeconds: measurement.totalElapsed.Seconds(),
		TotalElapsedSeconds:            (setupElapsed + warmup.totalElapsed + measurement.totalElapsed).Seconds(),
		AmountMinor:                    cfg.amount, Currency: strings.ToUpper(cfg.currency),
		SuccessfulPayments: successful, FailedPayments: measurement.result.errors,
		HTTPRequests:          measurement.result.requests,
		PaymentsPerSecond:     float64(successful) / seconds,
		HTTPRequestsPerSecond: float64(measurement.result.requests) / seconds,
		ErrorSample:           measurement.result.sample, GeneratedAt: time.Now().UTC(),
	}
	if successful > 0 {
		out.MinMilliseconds = float64(latencies[0]) / float64(time.Millisecond)
		out.MaxMilliseconds = float64(latencies[len(latencies)-1]) / float64(time.Millisecond)
		out.P50Milliseconds = percentile(latencies, 0.50)
		out.P95Milliseconds = percentile(latencies, 0.95)
		out.P99Milliseconds = percentile(latencies, 0.99)
	}
	if len(createLatencies) > 0 {
		out.CreateP50Milliseconds = percentile(createLatencies, 0.50)
		out.CreateP95Milliseconds = percentile(createLatencies, 0.95)
		out.CreateP99Milliseconds = percentile(createLatencies, 0.99)
	}
	if len(confirmLatencies) > 0 {
		out.ConfirmP50Milliseconds = percentile(confirmLatencies, 0.50)
		out.ConfirmP95Milliseconds = percentile(confirmLatencies, 0.95)
		out.ConfirmP99Milliseconds = percentile(confirmLatencies, 0.99)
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
	fmt.Printf("Setup duration:         %.2fs\n", r.SetupDurationSeconds)
	fmt.Printf("Warm-up:                %s (measured %.2fs; drain %.2fs; successful %d; failed %d)\n", r.ConfiguredWarmup, r.WarmupActualDurationSeconds, r.WarmupDrainDurationSeconds, r.WarmupSuccessfulPayments, r.WarmupFailedPayments)
	fmt.Printf("Measurement:            %s (measured %.2fs; drain %.2fs; phase total %.2fs)\n", r.ConfiguredDuration, r.ActualDurationSeconds, r.DrainDurationSeconds, r.MeasurementTotalElapsedSeconds)
	fmt.Printf("Overall elapsed:        %.2fs (setup + warm-up + measurement + drains)\n", r.TotalElapsedSeconds)
	fmt.Printf("Amount:                 %d %s minor units\n", r.AmountMinor, r.Currency)
	fmt.Printf("Successful payments:    %d\n", r.SuccessfulPayments)
	fmt.Printf("Failed payments:        %d\n", r.FailedPayments)
	fmt.Printf("HTTP requests:          %d\n", r.HTTPRequests)
	fmt.Printf("Payments / second:       %.2f\n", r.PaymentsPerSecond)
	fmt.Printf("HTTP requests / second:  %.2f\n", r.HTTPRequestsPerSecond)
	fmt.Printf("End-to-end P50 / P95 / P99: %.2f / %.2f / %.2f ms\n", r.P50Milliseconds, r.P95Milliseconds, r.P99Milliseconds)
	fmt.Printf("Create P50 / P95 / P99:     %.2f / %.2f / %.2f ms\n", r.CreateP50Milliseconds, r.CreateP95Milliseconds, r.CreateP99Milliseconds)
	fmt.Printf("Confirm P50 / P95 / P99:    %.2f / %.2f / %.2f ms\n", r.ConfirmP50Milliseconds, r.ConfirmP95Milliseconds, r.ConfirmP99Milliseconds)
	fmt.Printf("End-to-end min / max:       %.2f / %.2f ms\n", r.MinMilliseconds, r.MaxMilliseconds)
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
