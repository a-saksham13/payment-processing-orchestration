package processor

import (
	"context"
	"errors"
	"fmt"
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
	PaymentIntentID string
	AuthorizationID string
	Amount          int64
	Currency        string
}

type CaptureResult struct {
	CaptureID          string
	ProcessorReference string
}

type PaymentProcessor interface {
	Authorize(ctx context.Context, req AuthorizationRequest) (AuthorizationResult, error)
	Capture(ctx context.Context, req CaptureRequest) (CaptureResult, error)
}

// SimulatedProcessor provides deterministic outcomes for local learning and tests.
// It never handles real card data or contacts a banking network.
type SimulatedProcessor struct {
	sequence atomic.Uint64
}

func NewSimulatedProcessor() *SimulatedProcessor {
	return &SimulatedProcessor{}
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
	return CaptureResult{
		CaptureID:          s.next("cap"),
		ProcessorReference: s.next("proc"),
	}, nil
}
