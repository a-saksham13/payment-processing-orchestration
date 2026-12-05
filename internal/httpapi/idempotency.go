package httpapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strings"

	"github.com/example/payrail/internal/store"
)

const (
	idempotencyHeader = "Idempotency-Key"
	maxIdempotencyKey = 255
	maxIdempotentBody = 1 << 20
)

type idempotencyMiddleware struct {
	store store.IdempotencyRepository
}

func (m idempotencyMiddleware) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only mutate operations need replay protection. GET requests remain
		// ordinary reads, and clients may omit the key during this learning stage.
		if r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}

		rawKey := r.Header.Get(idempotencyHeader)
		key := strings.TrimSpace(rawKey)
		if key == "" {
			next.ServeHTTP(w, r)
			return
		}
		if len(key) > maxIdempotencyKey {
			writeError(w, http.StatusBadRequest, "invalid_idempotency_key", "Idempotency-Key must be 255 characters or fewer")
			return
		}

		body, err := io.ReadAll(io.LimitReader(r.Body, maxIdempotentBody+1))
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_body", "could not read request body")
			return
		}
		if len(body) > maxIdempotentBody {
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds 1 MiB")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))

		scope := r.Method + " " + r.URL.RequestURI()
		hashInput := r.Method + "\n" + r.URL.RequestURI() + "\n" + string(body)
		digest := sha256.Sum256([]byte(hashInput))
		requestHash := hex.EncodeToString(digest[:])

		reservation, err := m.store.BeginIdempotency(scope, key, requestHash)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "idempotency_store_error", "could not reserve idempotency key")
			return
		}

		switch reservation.Decision {
		case store.IdempotencyReplay:
			if reservation.ContentType != "" {
				w.Header().Set("Content-Type", reservation.ContentType)
			}
			w.Header().Set("Idempotency-Replayed", "true")
			w.WriteHeader(reservation.StatusCode)
			_, _ = w.Write(reservation.Body)
			return
		case store.IdempotencyInProgress:
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusConflict, "idempotency_key_in_use", "a request with this idempotency key is still being processed")
			return
		case store.IdempotencyKeyConflict:
			writeError(w, http.StatusConflict, "idempotency_key_reused", "this idempotency key was already used with a different request")
			return
		case store.IdempotencyReserved:
			// Continue below and record the first response.
		default:
			writeError(w, http.StatusInternalServerError, "idempotency_store_error", "idempotency store returned an unknown decision")
			return
		}

		capture := newResponseCapture()
		completed := false
		defer func() {
			if !completed {
				// If the handler panics, release the reservation so a retry can
				// execute. net/http will still handle the panic normally.
				_ = m.store.AbandonIdempotency(scope, key)
			}
		}()

		next.ServeHTTP(capture, r)
		status := capture.statusCode
		if status == 0 {
			status = http.StatusOK
		}
		if err := m.store.CompleteIdempotency(scope, key, status, capture.header.Get("Content-Type"), capture.body.Bytes()); err != nil {
			// The in-memory implementation cannot normally fail here. A future
			// durable store must make completion atomic with the stored response.
			writeError(w, http.StatusInternalServerError, "idempotency_store_error", "the operation ran but its response could not be recorded; retrieve the resource before retrying")
			return
		}
		completed = true

		for name, values := range capture.header {
			for _, value := range values {
				w.Header().Add(name, value)
			}
		}
		w.WriteHeader(status)
		_, _ = w.Write(capture.body.Bytes())
	})
}

type responseCapture struct {
	header     http.Header
	statusCode int
	body       bytes.Buffer
}

func newResponseCapture() *responseCapture {
	return &responseCapture{header: make(http.Header)}
}

func (c *responseCapture) Header() http.Header { return c.header }

func (c *responseCapture) WriteHeader(statusCode int) {
	if c.statusCode != 0 {
		return
	}
	c.statusCode = statusCode
}

func (c *responseCapture) Write(body []byte) (int, error) {
	if c.statusCode == 0 {
		c.WriteHeader(http.StatusOK)
	}
	return c.body.Write(body)
}
