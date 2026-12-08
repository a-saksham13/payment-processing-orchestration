package httpapi

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/example/payrail/internal/processor"
)

func TestFaultInjectionHandlerSchedulesAllowedOperation(t *testing.T) {
	proc := processor.NewSimulatedProcessor()
	handler := NewFaultInjectionHandler(proc)
	request := httptest.NewRequest(http.MethodPost, "/debug/faults", bytes.NewBufferString(`{"operation":"capture","count":2}`))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestFaultInjectionHandlerRejectsInvalidOperation(t *testing.T) {
	proc := processor.NewSimulatedProcessor()
	handler := NewFaultInjectionHandler(proc)
	request := httptest.NewRequest(http.MethodPost, "/debug/faults", bytes.NewBufferString(`{"operation":"delete_database","count":1}`))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
}
