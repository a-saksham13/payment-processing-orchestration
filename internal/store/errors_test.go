package store

import (
	"errors"
	"strings"
	"testing"
)

func TestSQLConflictErrorPreservesConflictSemanticsAndDiagnostic(t *testing.T) {
	cause := errors.New(`duplicate key violates unique constraint "captures_processor_capture_id_key"`)
	err := &SQLConflictError{SQLState: "23505", Cause: cause}
	if !errors.Is(err, ErrConflict) {
		t.Fatal("SQL conflict should remain compatible with errors.Is(ErrConflict)")
	}
	if !errors.Is(err, cause) {
		t.Fatal("SQL conflict should preserve its underlying driver error")
	}
	if !strings.Contains(err.Error(), "captures_processor_capture_id_key") {
		t.Fatalf("diagnostic does not contain the constraint name: %v", err)
	}
}

func TestCapturePersistenceErrorReportsStageAndWrapsCause(t *testing.T) {
	cause := &SQLConflictError{SQLState: "23505", Cause: errors.New("duplicate key")}
	err := &CapturePersistenceError{Stage: "insert_capture", Detail: "payment_intent_id=pi_test", Cause: cause}
	if !errors.Is(err, ErrConflict) {
		t.Fatal("capture persistence wrapper should preserve conflict semantics")
	}
	if !strings.Contains(err.Error(), "insert_capture") || !strings.Contains(err.Error(), "pi_test") {
		t.Fatalf("capture persistence diagnostic is incomplete: %v", err)
	}
	if !strings.Contains(err.Error(), "duplicate key") {
		t.Fatalf("capture persistence diagnostic omitted its underlying cause: %v", err)
	}
}
