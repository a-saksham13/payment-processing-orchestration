package processor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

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

type PaymentProcessor interface {
	Authorize(ctx context.Context, req AuthorizationRequest) (AuthorizationResult, error)
	Capture(ctx context.Context, req CaptureRequest) (CaptureResult, error)
	Refund(ctx context.Context, req RefundRequest) (RefundResult, error)
}

// SimulatedProcessor provides deterministic outcomes for local learning and tests.
// It never handles real card data or contacts a banking network.
type captureCacheEntry struct {
	request CaptureRequest
	result  CaptureResult
}

type refundCacheEntry struct {
	request RefundRequest
	result  RefundResult
}

type SimulatedProcessor struct {
	sequence atomic.Uint64
	mu       sync.Mutex
	captures map[string]captureCacheEntry
	refunds  map[string]refundCacheEntry
}

func NewSimulatedProcessor() *SimulatedProcessor {
	return &SimulatedProcessor{captures: make(map[string]captureCacheEntry), refunds: make(map[string]refundCacheEntry)}
}

func (s *SimulatedProcessor) next(prefix string) string {
	return fmt.Sprintf("%s_%06d", prefix, s.sequence.Add(1))
}

func (s *SimulatedProcessor) Authorize(ctx context.Context, req AuthorizationRequest) (AuthorizationResult, error) {
	if err := ctx.Err(); err != nil {
		return AuthorizationResult{}, err
	}

	switch req.PaymentMethod.TestScenario {
	case domain.ScenarioSuccess:
		return AuthorizationResult{
			Outcome:            OutcomeAuthorized,
			AuthorizationID:    s.next("auth"),
			ProcessorReference: s.next("proc"),
		}, nil
	case domain.ScenarioDecline:
		return AuthorizationResult{
			Outcome:        OutcomeDeclined,
			FailureCode:    "card_declined",
			FailureMessage: "The simulated issuer declined this payment method.",
		}, nil
	case domain.ScenarioRequiresAction:
		if !req.Authenticated {
			return AuthorizationResult{Outcome: OutcomeRequiresAction}, nil
		}
		return AuthorizationResult{
			Outcome:            OutcomeAuthorized,
			AuthorizationID:    s.next("auth"),
			ProcessorReference: s.next("proc"),
		}, nil
	case domain.ScenarioAmbiguous:
		// The simulated processor accepted the request but the caller cannot
		// establish the outcome. The service must not label this a decline.
		return AuthorizationResult{
			Outcome:            OutcomeUnknown,
			ProcessorReference: s.next("proc_unknown"),
		}, nil
	default:
		return AuthorizationResult{}, errors.New("unsupported simulated payment scenario")
	}
}

func (s *SimulatedProcessor) Capture(ctx context.Context, req CaptureRequest) (CaptureResult, error) {
	if err := ctx.Err(); err != nil {
		return CaptureResult{}, err
	}
	if req.Amount <= 0 {
		return CaptureResult{}, errors.New("capture amount must be positive")
	}
	if req.AuthorizationID == "" {
		return CaptureResult{}, errors.New("authorization_id is required")
	}
	key := req.IdempotencyKey
	if key == "" {
		key = req.PaymentIntentID + "/capture"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.captures[key]; ok {
		if existing.request.PaymentIntentID != req.PaymentIntentID ||
			existing.request.AuthorizationID != req.AuthorizationID ||
			existing.request.Amount != req.Amount || existing.request.Currency != req.Currency {
			return CaptureResult{}, errors.New("capture idempotency key was reused with different parameters")
		}
		return existing.result, nil
	}
	result := CaptureResult{
		CaptureID:          s.next("pcap"),
		ProcessorReference: s.next("proc"),
	}
	s.captures[key] = captureCacheEntry{request: req, result: result}
	return result, nil
}

// Refund is deterministic and idempotent for a refund operation key. A real
// processor adapter would pass this key to its upstream API.
func (s *SimulatedProcessor) Refund(ctx context.Context, req RefundRequest) (RefundResult, error) {
	if err := ctx.Err(); err != nil {
		return RefundResult{}, err
	}
	if req.Amount <= 0 || req.RefundID == "" || req.CaptureID == "" {
		return RefundResult{}, errors.New("refund ID, capture ID, and positive amount are required")
	}
	key := req.IdempotencyKey
	if key == "" {
		key = req.RefundID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.refunds[key]; ok {
		if existing.request.RefundID != req.RefundID ||
			existing.request.PaymentIntentID != req.PaymentIntentID ||
			existing.request.CaptureID != req.CaptureID ||
			existing.request.Amount != req.Amount || existing.request.Currency != req.Currency {
			return RefundResult{}, errors.New("refund idempotency key was reused with different parameters")
		}
		return existing.result, nil
	}
	result := RefundResult{ProcessorReference: s.next("pref")}
	s.refunds[key] = refundCacheEntry{request: req, result: result}
	return result, nil
}
