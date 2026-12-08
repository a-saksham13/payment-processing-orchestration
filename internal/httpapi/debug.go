package httpapi

import (
	"net/http"
	"strings"

	"github.com/example/payrail/internal/observability"
)

type postSuccessFaultInjector interface {
	InjectPostSuccessFailure(operation string, count int) error
}

// NewFaultInjectionHandler exposes controlled failures for local reliability
// exercises. The application registers this handler only when explicitly
// enabled and bound to a loopback interface.
func NewFaultInjectionHandler(injector postSuccessFaultInjector, metrics ...*observability.Metrics) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST is required")
			return
		}
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
			return
		}
		var request struct {
			Operation string `json:"operation"`
			Count     int    `json:"count"`
		}
		if err := decodeJSON(w, r, &request); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		if err := injector.InjectPostSuccessFailure(request.Operation, request.Count); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_fault", err.Error())
			return
		}
		if len(metrics) > 0 && metrics[0] != nil {
			metrics[0].RecordFaultInjection(request.Operation)
		}
		writeJSON(w, http.StatusAccepted, map[string]any{
			"status":      "scheduled",
			"operation":   request.Operation,
			"count":       request.Count,
			"description": "the next successful processor operation(s) will lose their response after the simulated processor records success",
		})
	})
}
