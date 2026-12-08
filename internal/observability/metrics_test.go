package observability

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestInstrumentHTTPAndPrometheusMetrics(t *testing.T) {
	metrics := NewMetrics()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/payments/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	handler := InstrumentHTTP(metrics, mux)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/payments/pi_secret_123", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status=%d", recorder.Code)
	}
	metrics.RecordWebhookAttempt("success", 150*time.Millisecond)
	metrics.RecordWebhookRetry(false)
	metrics.RecordWebhookRetry(true)
	metrics.RecordReconciliation("payment", "resolved")
	metrics.RecordReconciliationRun()

	metricsRecorder := httptest.NewRecorder()
	metrics.ServeHTTP(metricsRecorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body, err := io.ReadAll(metricsRecorder.Result().Body)
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	for _, expected := range []string{
		`payrail_http_requests_total{method="GET",route="GET /v1/payments/{id}",status="404"} 1`,
		`payrail_webhook_delivery_attempts_total{result="success"} 1`,
		`payrail_webhook_retries_total 1`,
		`payrail_webhook_dead_letters_total 1`,
		`payrail_reconciliation_runs_total 1`,
		`payrail_reconciliation_operations_total{kind="payment",result="resolved"} 1`,
	} {
		if !strings.Contains(text, expected) {
			t.Errorf("metrics output missing %q:\n%s", expected, text)
		}
	}
	if strings.Contains(text, "pi_secret_123") {
		t.Fatal("metrics must not expose resource IDs")
	}
}
