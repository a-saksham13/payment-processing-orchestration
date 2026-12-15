package store

import (
	"errors"
	"fmt"
)

// SQLConflictError preserves the PostgreSQL diagnostic while retaining the
// repository's normal conflict semantics for callers using errors.Is.
type SQLConflictError struct {
	SQLState string
	Cause    error
}

func (e *SQLConflictError) Error() string {
	if e == nil {
		return ErrConflict.Error()
	}
	if e.Cause != nil {
		return fmt.Sprintf("PostgreSQL conflict (SQLSTATE %s): %v", e.SQLState, e.Cause)
	}
	return fmt.Sprintf("PostgreSQL conflict (SQLSTATE %s)", e.SQLState)
}

func (e *SQLConflictError) Unwrap() error { return e.Cause }

func (e *SQLConflictError) Is(target error) bool {
	return target == ErrConflict || errors.Is(e.Cause, target)
}

// CapturePersistenceError identifies the transactional stage that failed.
// Cause is intentionally retained for internal logs; API responses remain
// sanitized by the service error mapper.
type CapturePersistenceError struct {
	Stage  string
	Detail string
	Cause  error
}

func (e *CapturePersistenceError) Error() string {
	if e == nil {
		return "capture persistence failed"
	}
	message := "capture persistence failed"
	if e.Stage != "" {
		message += " at " + e.Stage
	}
	if e.Detail != "" {
		message += ": " + e.Detail
	}
	if e.Cause != nil {
		if e.Detail == "" {
			message += ": " + e.Cause.Error()
		} else {
			message += " (cause: " + e.Cause.Error() + ")"
		}
	}
	return message
}

func (e *CapturePersistenceError) Unwrap() error { return e.Cause }
