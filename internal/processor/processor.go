package processor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"

	"github.com/example/payrail/internal/domain"
)

type AuthorizationOutcome string

const (
	OutcomeAuthorized     AuthorizationOutcome = "authorized"
	OutcomeDeclined       AuthorizationOutcome = "declined"
	OutcomeRequiresAction AuthorizationOutcome = "requires_action"
	OutcomeUnknown        AuthorizationOutcome = "unknown"
)

type AuthorizationRequest struct {
	IdempotencyKey  string
	PaymentIntentID string
	PaymentMethod   domain.PaymentMethod
	Amount          int64
	Currency        string
	Authenticated   bool
}

type AuthorizationResult struct {
	Outcome            AuthorizationOutcome
	AuthorizationID    string
	ProcessorReference string
	FailureCode        string
	FailureMessage     string
}

type CaptureRequest struct {
	IdempotencyKey  string
	PaymentIntentID string
	AuthorizationID string
	Amount          int64
	Currency        string
}

type CaptureResult struct {
	CaptureID          string
	ProcessorReference string
}

type RefundRequest struct {
	IdempotencyKey  string
	RefundID        string
	PaymentIntentID string
	CaptureID       string
	Amount          int64
	Currency        string
}

type RefundResult struct {
	ProcessorReference string
}

// Lookup types distinguish an operation that is not known to the processor
// from one that completed but whose original response was lost.
type AuthorizationLookup struct {
	Found  bool
	Result AuthorizationResult
}

type CaptureLookup struct {
	Found   bool
	Request CaptureRequest
	Result  CaptureResult
}

type RefundLookup struct {
	Found   bool
	Request RefundRequest
	Result  RefundResult
}

type PaymentProcessor interface {
	Authorize(ctx context.Context, req AuthorizationRequest) (AuthorizationResult, error)
	Capture(ctx context.Context, req CaptureRequest) (CaptureResult, error)
	Refund(ctx context.Context, req RefundRequest) (RefundResult, error)
	LookupAuthorization(ctx context.Context, idempotencyKey string) (AuthorizationLookup, error)
	LookupCapture(ctx context.Context, idempotencyKey string) (CaptureLookup, error)
	LookupRefund(ctx context.Context, idempotencyKey string) (RefundLookup, error)
}

type authorizationCacheEntry struct {
	request AuthorizationRequest
	result  AuthorizationResult
}

type captureCacheEntry struct {
	request CaptureRequest
	result  CaptureResult
}

type refundCacheEntry struct {
	request RefundRequest
	result  RefundResult
}

// SimulatedProcessor provides deterministic outcomes for local learning and tests.
// It retains processor-side operation records so reconciliation can discover
// successful operations whose HTTP response was deliberately lost.
type SimulatedProcessor struct {
	mu                  sync.Mutex
	authorizations      map[string]authorizationCacheEntry
	captures            map[string]captureCacheEntry
	refunds             map[string]refundCacheEntry
	postSuccessFailures map[string]int
}

func NewSimulatedProcessor() *SimulatedProcessor {
	return &SimulatedProcessor{
		authorizations:      make(map[string]authorizationCacheEntry),
		captures:            make(map[string]captureCacheEntry),
		refunds:             make(map[string]refundCacheEntry),
		postSuccessFailures: make(map[string]int),
	}
}

// stableProcessorID derives provider-side object IDs from an operation's
// idempotency key. The simulator's cache is process-local, but IDs remain
// stable across PayRail restarts. This prevents a restarted simulator from
// reusing capture IDs that are still protected by PostgreSQL unique indexes.
func stableProcessorID(prefix, operation, idempotencyKey string) string {
	digest := sha256.Sum256([]byte(operation + "\x00" + idempotencyKey))
	return prefix + "_" + hex.EncodeToString(digest[:12])
}

// InjectPostSuccessFailure makes the next count successful operations of the
// named kind lose their response after the processor has stored the result.
// This is a controlled fault-injection hook for local reliability exercises.
func (s *SimulatedProcessor) InjectPostSuccessFailure(operation string, count int) error {
	if count <= 0 {
		return errors.New("failure count must be positive")
	}
	switch operation {
	case "authorize", "capture", "refund":
	default:
		return errors.New("operation must be authorize, capture, or refund")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.postSuccessFailures[operation] += count
	return nil
}

func (s *SimulatedProcessor) consumePostSuccessFailureLocked(operation string) bool {
	if s.postSuccessFailures[operation] <= 0 {
		return false
	}
	s.postSuccessFailures[operation]--
	return true
}

func authorizationKey(req AuthorizationRequest) string {
	if req.IdempotencyKey != "" {
		return req.IdempotencyKey
	}
	return req.PaymentIntentID + "/authorize"
}

func captureKey(req CaptureRequest) string {
	if req.IdempotencyKey != "" {
		return req.IdempotencyKey
	}
	return req.PaymentIntentID + "/capture"
}

func refundKey(req RefundRequest) string {
	if req.IdempotencyKey != "" {
		return req.IdempotencyKey
	}
	return req.RefundID
}

func sameAuthorizationRequest(a, b AuthorizationRequest) bool {
	return a.PaymentIntentID == b.PaymentIntentID && a.PaymentMethod.ID == b.PaymentMethod.ID &&
		a.Amount == b.Amount && a.Currency == b.Currency && a.Authenticated == b.Authenticated
}

func sameCaptureRequest(a, b CaptureRequest) bool {
	return a.PaymentIntentID == b.PaymentIntentID && a.AuthorizationID == b.AuthorizationID &&
		a.Amount == b.Amount && a.Currency == b.Currency
}

func sameRefundRequest(a, b RefundRequest) bool {
	return a.RefundID == b.RefundID && a.PaymentIntentID == b.PaymentIntentID &&
		a.CaptureID == b.CaptureID && a.Amount == b.Amount && a.Currency == b.Currency
}

func (s *SimulatedProcessor) Authorize(ctx context.Context, req AuthorizationRequest) (AuthorizationResult, error) {
	if err := ctx.Err(); err != nil {
		return AuthorizationResult{}, err
	}
	if req.PaymentIntentID == "" || req.PaymentMethod.ID == "" || req.Amount <= 0 {
		return AuthorizationResult{}, errors.New("payment intent, payment method, and positive amount are required")
	}
	key := authorizationKey(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.authorizations[key]; ok {
		if !sameAuthorizationRequest(existing.request, req) {
			return AuthorizationResult{}, errors.New("authorization idempotency key was reused with different parameters")
		}
		return existing.result, nil
	}

	result := AuthorizationResult{}
	switch req.PaymentMethod.TestScenario {
	case domain.ScenarioSuccess:
		result = AuthorizationResult{Outcome: OutcomeAuthorized, AuthorizationID: stableProcessorID("auth", "authorize", key), ProcessorReference: stableProcessorID("proc", "authorize-reference", key)}
	case domain.ScenarioDecline:
		result = AuthorizationResult{Outcome: OutcomeDeclined, FailureCode: "card_declined", FailureMessage: "The simulated issuer declined this payment method."}
	case domain.ScenarioRequiresAction:
		if !req.Authenticated {
			result = AuthorizationResult{Outcome: OutcomeRequiresAction}
		} else {
			result = AuthorizationResult{Outcome: OutcomeAuthorized, AuthorizationID: stableProcessorID("auth", "authorize", key), ProcessorReference: stableProcessorID("proc", "authorize-reference", key)}
		}
	case domain.ScenarioAmbiguous:
		// The processor accepted the authorization. Only the response is
		// ambiguous, so lookup can later recover this authoritative result.
		result = AuthorizationResult{Outcome: OutcomeAuthorized, AuthorizationID: stableProcessorID("auth", "authorize", key), ProcessorReference: stableProcessorID("proc", "authorize-reference", key)}
	default:
		return AuthorizationResult{}, errors.New("unsupported simulated payment scenario")
	}
	s.authorizations[key] = authorizationCacheEntry{request: req, result: result}

	if result.Outcome == OutcomeAuthorized && s.consumePostSuccessFailureLocked("authorize") {
		return AuthorizationResult{Outcome: OutcomeUnknown, ProcessorReference: result.ProcessorReference}, errors.New("simulated authorization response lost after processor success")
	}
	if req.PaymentMethod.TestScenario == domain.ScenarioAmbiguous && result.Outcome == OutcomeAuthorized {
		return AuthorizationResult{Outcome: OutcomeUnknown, ProcessorReference: result.ProcessorReference}, nil
	}
	return result, nil
}

func (s *SimulatedProcessor) Capture(ctx context.Context, req CaptureRequest) (CaptureResult, error) {
	if err := ctx.Err(); err != nil {
		return CaptureResult{}, err
	}
	if req.Amount <= 0 || req.AuthorizationID == "" || req.PaymentIntentID == "" {
		return CaptureResult{}, errors.New("payment intent, authorization ID, and positive amount are required")
	}
	key := captureKey(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.captures[key]; ok {
		if !sameCaptureRequest(existing.request, req) {
			return CaptureResult{}, errors.New("capture idempotency key was reused with different parameters")
		}
		return existing.result, nil
	}
	result := CaptureResult{CaptureID: stableProcessorID("pcap", "capture", key), ProcessorReference: stableProcessorID("proc", "capture-reference", key)}
	s.captures[key] = captureCacheEntry{request: req, result: result}
	if s.consumePostSuccessFailureLocked("capture") {
		return result, errors.New("simulated capture response lost after processor success")
	}
	return result, nil
}

func (s *SimulatedProcessor) Refund(ctx context.Context, req RefundRequest) (RefundResult, error) {
	if err := ctx.Err(); err != nil {
		return RefundResult{}, err
	}
	if req.Amount <= 0 || req.RefundID == "" || req.CaptureID == "" {
		return RefundResult{}, errors.New("refund ID, capture ID, and positive amount are required")
	}
	key := refundKey(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.refunds[key]; ok {
		if !sameRefundRequest(existing.request, req) {
			return RefundResult{}, errors.New("refund idempotency key was reused with different parameters")
		}
		return existing.result, nil
	}
	result := RefundResult{ProcessorReference: stableProcessorID("pref", "refund-reference", key)}
	s.refunds[key] = refundCacheEntry{request: req, result: result}
	if s.consumePostSuccessFailureLocked("refund") {
		return result, errors.New("simulated refund response lost after processor success")
	}
	return result, nil
}

func (s *SimulatedProcessor) LookupAuthorization(ctx context.Context, key string) (AuthorizationLookup, error) {
	if err := ctx.Err(); err != nil {
		return AuthorizationLookup{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.authorizations[key]
	return AuthorizationLookup{Found: ok, Result: entry.result}, nil
}

func (s *SimulatedProcessor) LookupCapture(ctx context.Context, key string) (CaptureLookup, error) {
	if err := ctx.Err(); err != nil {
		return CaptureLookup{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.captures[key]
	return CaptureLookup{Found: ok, Request: entry.request, Result: entry.result}, nil
}

func (s *SimulatedProcessor) LookupRefund(ctx context.Context, key string) (RefundLookup, error) {
	if err := ctx.Err(); err != nil {
		return RefundLookup{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.refunds[key]
	return RefundLookup{Found: ok, Request: entry.request, Result: entry.result}, nil
}
