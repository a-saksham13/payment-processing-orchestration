package service

import (
	"errors"

	"github.com/example/payrail/internal/store"
)

type Error struct {
	Code          string
	Message       string
	HTTPStatus    int
	InternalCause error // logged by the HTTP handler; never returned to clients
}

func (e *Error) Error() string { return e.Message }

func BadRequest(message string) error {
	return &Error{Code: "invalid_request", Message: message, HTTPStatus: 400}
}

func Conflict(message string) error {
	return &Error{Code: "invalid_state", Message: message, HTTPStatus: 409}
}

func NotFound(message string) error {
	return &Error{Code: "not_found", Message: message, HTTPStatus: 404}
}

func Internal(message string) error {
	return &Error{Code: "internal_error", Message: message, HTTPStatus: 500}
}

func MapStoreError(err error, resource string) error {
	if errors.Is(err, store.ErrNotFound) {
		return NotFound(resource + " not found")
	}
	if errors.Is(err, store.ErrConflict) {
		conflict := Conflict(resource + " is in a state that does not allow this operation").(*Error)
		var captureErr *store.CapturePersistenceError
		if errors.As(err, &captureErr) {
			conflict.InternalCause = captureErr
		}
		return conflict
	}
	return err
}
