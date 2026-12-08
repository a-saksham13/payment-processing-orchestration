package observability

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type httpMetricKey struct{ method, route, status string }

// Metrics is a small dependency-free Prometheus text exporter for the learning
// project. It deliberately tracks bounded labels (route patterns, methods and
// outcomes), never raw URLs, IDs, customer data or payment amounts.
type Metrics struct {
	mu                   sync.Mutex
	httpRequests         map[httpMetricKey]uint64
	webhookAttempts      map[string]uint64
	webhookDurationCount uint64
	webhookDurationSum   float64
	webhookRetries       uint64
	webhookDeadLetters   uint64
	faultInjections      map[string]uint64
	reconciliation       map[string]uint64
	reconciliationRuns   uint64
	workerErrors         map[string]uint64
}

func NewMetrics() *Metrics {
	return &Metrics{
		httpRequests:    make(map[httpMetricKey]uint64),
		webhookAttempts: make(map[string]uint64),
		faultInjections: make(map[string]uint64),
		reconciliation:  make(map[string]uint64),
		workerErrors:    make(map[string]uint64),
	}
}

func (m *Metrics) RecordHTTPRequest(method, route string, status int) {
	if m == nil {
		return
	}
	if route == "" {
		route = "unmatched"
	}
	m.mu.Lock()
	m.httpRequests[httpMetricKey{method: method, route: route, status: strconv.Itoa(status)}]++
	m.mu.Unlock()
}

func (m *Metrics) RecordWebhookAttempt(result string, duration time.Duration) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.webhookAttempts[result]++
	m.webhookDurationCount++
	m.webhookDurationSum += duration.Seconds()
	m.mu.Unlock()
}

func (m *Metrics) RecordWebhookRetry(deadLetter bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if deadLetter {
		m.webhookDeadLetters++
	} else {
		m.webhookRetries++
	}
	m.mu.Unlock()
}

func (m *Metrics) RecordReconciliation(kind, result string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.reconciliation[kind+"\x00"+result]++
	m.mu.Unlock()
}

func (m *Metrics) RecordReconciliationRun() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.reconciliationRuns++
	m.mu.Unlock()
}

func (m *Metrics) RecordWorkerError(worker string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.workerErrors[worker]++
	m.mu.Unlock()
}

func (m *Metrics) RecordFaultInjection(operation string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.faultInjections[operation]++
	m.mu.Unlock()
}

func (m *Metrics) Handler() http.Handler { return m }

func (m *Metrics) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	m.mu.Lock()
	defer m.mu.Unlock()

	fmt.Fprintln(w, "# HELP payrail_http_requests_total Total HTTP requests handled by route.")
	fmt.Fprintln(w, "# TYPE payrail_http_requests_total counter")
	httpKeys := make([]httpMetricKey, 0, len(m.httpRequests))
	for key := range m.httpRequests {
		httpKeys = append(httpKeys, key)
	}
	sort.Slice(httpKeys, func(i, j int) bool {
		a, b := httpKeys[i], httpKeys[j]
		return a.method+"|"+a.route+"|"+a.status < b.method+"|"+b.route+"|"+b.status
	})
	for _, key := range httpKeys {
		fmt.Fprintf(w, "payrail_http_requests_total{method=%q,route=%q,status=%q} %d\n", key.method, key.route, key.status, m.httpRequests[key])
	}

	fmt.Fprintln(w, "# HELP payrail_webhook_delivery_attempts_total Webhook HTTP delivery attempts by result.")
	fmt.Fprintln(w, "# TYPE payrail_webhook_delivery_attempts_total counter")
	results := sortedKeys(m.webhookAttempts)
	for _, result := range results {
		fmt.Fprintf(w, "payrail_webhook_delivery_attempts_total{result=%q} %d\n", result, m.webhookAttempts[result])
	}
	fmt.Fprintln(w, "# HELP payrail_webhook_delivery_duration_seconds_sum Total time spent in webhook HTTP attempts.")
	fmt.Fprintln(w, "# TYPE payrail_webhook_delivery_duration_seconds_sum counter")
	fmt.Fprintf(w, "payrail_webhook_delivery_duration_seconds_sum %s\n", strconv.FormatFloat(m.webhookDurationSum, 'f', 6, 64))
	fmt.Fprintln(w, "# HELP payrail_webhook_delivery_duration_seconds_count Number of webhook HTTP attempts timed.")
	fmt.Fprintln(w, "# TYPE payrail_webhook_delivery_duration_seconds_count counter")
	fmt.Fprintf(w, "payrail_webhook_delivery_duration_seconds_count %d\n", m.webhookDurationCount)
	fmt.Fprintln(w, "# HELP payrail_webhook_retries_total Scheduled webhook retries.")
	fmt.Fprintln(w, "# TYPE payrail_webhook_retries_total counter")
	fmt.Fprintf(w, "payrail_webhook_retries_total %d\n", m.webhookRetries)
	fmt.Fprintln(w, "# HELP payrail_webhook_dead_letters_total Deliveries moved to the dead-letter state.")
	fmt.Fprintln(w, "# TYPE payrail_webhook_dead_letters_total counter")
	fmt.Fprintf(w, "payrail_webhook_dead_letters_total %d\n", m.webhookDeadLetters)

	fmt.Fprintln(w, "# HELP payrail_processor_fault_injections_total Controlled response-loss faults scheduled for the processor simulator.")
	fmt.Fprintln(w, "# TYPE payrail_processor_fault_injections_total counter")
	for _, operation := range sortedKeys(m.faultInjections) {
		fmt.Fprintf(w, "payrail_processor_fault_injections_total{operation=%q} %d\n", operation, m.faultInjections[operation])
	}

	fmt.Fprintln(w, "# HELP payrail_reconciliation_runs_total Reconciliation passes executed.")
	fmt.Fprintln(w, "# TYPE payrail_reconciliation_runs_total counter")
	fmt.Fprintf(w, "payrail_reconciliation_runs_total %d\n", m.reconciliationRuns)
	fmt.Fprintln(w, "# HELP payrail_reconciliation_operations_total Reconciliation candidates by operation and outcome.")
	fmt.Fprintln(w, "# TYPE payrail_reconciliation_operations_total counter")
	for _, key := range sortedKeys(m.reconciliation) {
		parts := strings.SplitN(key, "\x00", 2)
		fmt.Fprintf(w, "payrail_reconciliation_operations_total{kind=%q,result=%q} %d\n", parts[0], parts[1], m.reconciliation[key])
	}
	fmt.Fprintln(w, "# HELP payrail_worker_errors_total Background worker batch errors by worker kind.")
	fmt.Fprintln(w, "# TYPE payrail_worker_errors_total counter")
	for _, worker := range sortedKeys(m.workerErrors) {
		fmt.Fprintf(w, "payrail_worker_errors_total{worker=%q} %d\n", worker, m.workerErrors[worker])
	}
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusRecorder) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(body)
}

// InstrumentHTTP records request counts using ServeMux's route pattern. Raw
// paths are intentionally excluded so customer/resource IDs don't create
// unbounded metric cardinality or leak into monitoring labels.
func InstrumentHTTP(metrics *Metrics, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(recorder, r)
		status := recorder.status
		if status == 0 {
			status = http.StatusOK
		}
		route := r.Pattern
		if route == "" {
			route = "unmatched"
		}
		metrics.RecordHTTPRequest(r.Method, route, status)
	})
}
