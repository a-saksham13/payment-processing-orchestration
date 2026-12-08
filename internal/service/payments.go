package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/example/payrail/internal/domain"
	"github.com/example/payrail/internal/processor"
	"github.com/example/payrail/internal/store"
)

type PaymentService struct {
	repo             store.Repository
	processor        processor.PaymentProcessor
	processingFeeBPS int64
	now              func() time.Time
	mu               sync.Mutex // Serializes this single-process learning implementation.
}

func NewPaymentService(repo store.Repository, paymentProcessor processor.PaymentProcessor, feeBPS ...int64) *PaymentService {
	bps := int64(290) // Illustrative local fee schedule, not Stripe pricing.
	if len(feeBPS) > 0 {
		bps = feeBPS[0]
	}
	if bps < 0 || bps > 10000 {
		panic("processing fee basis points must be between 0 and 10000")
	}
	return &PaymentService{repo: repo, processor: paymentProcessor, processingFeeBPS: bps, now: time.Now}
}

func (s *PaymentService) CreatePaymentMethod(customerID string, methodType domain.PaymentMethodType, scenario domain.TestScenario) (domain.PaymentMethod, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	customerID = strings.TrimSpace(customerID)
	if customerID == "" {
		return domain.PaymentMethod{}, BadRequest("customer_id is required")
	}
	if methodType == "" {
		methodType = domain.PaymentMethodCard
	}
	if methodType != domain.PaymentMethodCard {
		return domain.PaymentMethod{}, BadRequest("this project version supports simulated card payment methods only")
	}
	if scenario == "" {
		scenario = domain.ScenarioSuccess
	}
	switch scenario {
	case domain.ScenarioSuccess, domain.ScenarioDecline, domain.ScenarioRequiresAction, domain.ScenarioAmbiguous:
	default:
		return domain.PaymentMethod{}, BadRequest("test_scenario must be success, decline, requires_action, or ambiguous")
	}

	method := domain.PaymentMethod{
		ID:           newID("pm"),
		Object:       "payment_method",
		Type:         methodType,
		CustomerID:   customerID,
		TestScenario: scenario,
		Brand:        "visa",
		Last4:        "4242",
		CreatedAt:    s.now().UTC(),
	}
	if err := s.repo.CreatePaymentMethod(method); err != nil {
		return domain.PaymentMethod{}, Internal("could not create payment method")
	}
	return method, nil
}

func (s *PaymentService) GetPaymentMethod(id string) (domain.PaymentMethod, error) {
	method, err := s.repo.GetPaymentMethod(id)
	if err != nil {
		return domain.PaymentMethod{}, MapStoreError(err, "payment method")
	}
	return method, nil
}

func (s *PaymentService) CreatePaymentIntent(amount int64, currency, customerID string, captureMethod domain.CaptureMethod, confirmationMethod domain.ConfirmationMethod) (domain.PaymentIntent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	intent := domain.PaymentIntent{
		ID:                 newID("pi"),
		Object:             "payment_intent",
		CustomerID:         strings.TrimSpace(customerID),
		MerchantID:         domain.DemoMerchantID,
		Amount:             amount,
		Currency:           currency,
		Status:             domain.StatusRequiresPaymentMethod,
		CaptureMethod:      captureMethod,
		ConfirmationMethod: confirmationMethod,
		CreatedAt:          s.now().UTC(),
		UpdatedAt:          s.now().UTC(),
	}
	if err := intent.ValidateNew(); err != nil {
		return domain.PaymentIntent{}, BadRequest(err.Error())
	}
	event := s.newPaymentEvent("payment_intent.created", intent)
	if err := s.repo.CreatePaymentIntentWithEvent(intent, event); err != nil {
		return domain.PaymentIntent{}, Internal("could not create payment intent")
	}
	return intent, nil
}

func (s *PaymentService) GetPaymentIntent(id string) (domain.PaymentIntent, error) {
	intent, err := s.repo.GetPaymentIntent(id)
	if err != nil {
		return domain.PaymentIntent{}, MapStoreError(err, "payment intent")
	}
	return intent, nil
}

func (s *PaymentService) Confirm(ctx context.Context, intentID, paymentMethodID string) (domain.PaymentIntent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	intent, err := s.repo.GetPaymentIntent(intentID)
	if err != nil {
		return domain.PaymentIntent{}, MapStoreError(err, "payment intent")
	}
	if intent.Status != domain.StatusRequiresPaymentMethod && intent.Status != domain.StatusRequiresConfirmation {
		return domain.PaymentIntent{}, Conflict(fmt.Sprintf("cannot confirm a payment intent in status %q", intent.Status))
	}

	method, err := s.repo.GetPaymentMethod(paymentMethodID)
	if err != nil {
		return domain.PaymentIntent{}, MapStoreError(err, "payment method")
	}
	if method.CustomerID != intent.CustomerID {
		return domain.PaymentIntent{}, Conflict("payment method does not belong to the payment intent customer")
	}

	var attempt domain.PaymentAttempt
	if intent.ActiveAttemptID != "" {
		attempts, listErr := s.repo.ListAttempts(intent.ID)
		if listErr != nil {
			return domain.PaymentIntent{}, Internal("could not load payment attempts")
		}
		for _, candidate := range attempts {
			if candidate.ID == intent.ActiveAttemptID {
				attempt = candidate
				break
			}
		}
	}
	if attempt.ID != "" && attempt.PaymentMethodID != method.ID {
		return domain.PaymentIntent{}, Conflict("resumed confirmation must use the payment method from the active attempt")
	}
	newAttempt := attempt.ID == ""
	if newAttempt {
		if intent.Status != domain.StatusRequiresPaymentMethod {
			return domain.PaymentIntent{}, Conflict("no resumable payment attempt exists")
		}
		attempts, listErr := s.repo.ListAttempts(intent.ID)
		if listErr != nil {
			return domain.PaymentIntent{}, Internal("could not load payment attempts")
		}
		attempt = domain.PaymentAttempt{
			ID:              newID("pat"),
			PaymentIntentID: intent.ID,
			PaymentMethodID: method.ID,
			AttemptNumber:   len(attempts) + 1,
			Status:          domain.AttemptPending,
			CreatedAt:       s.now().UTC(),
			UpdatedAt:       s.now().UTC(),
		}
		intent.ActiveAttemptID = attempt.ID
	}

	intent.PaymentMethodID = method.ID
	intent.LastPaymentError = nil
	intent.NextAction = nil
	if newAttempt {
		// Persist the attempt before calling the external processor. If the
		// process crashes during the call, we retain a stable local attempt ID.
		if err := s.repo.SavePaymentState(intent, &attempt, nil); err != nil {
			return domain.PaymentIntent{}, Internal("could not persist payment attempt")
		}
	}
	if method.TestScenario == domain.ScenarioRequiresAction && !intent.AuthenticationDone {
		intent.Status = domain.StatusRequiresAction
		intent.NextAction = &domain.NextAction{Type: "simulated_3ds", Description: "Complete the simulated card authentication to continue."}
		attempt.Status = domain.AttemptRequiresAction
		attempt.UpdatedAt = s.now().UTC()
		return s.savePaymentState(intent, &attempt, "payment_intent.requires_action")
	}

	return s.authorize(ctx, intent, attempt, method)
}

func (s *PaymentService) CompleteAction(ctx context.Context, intentID string) (domain.PaymentIntent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	intent, err := s.repo.GetPaymentIntent(intentID)
	if err != nil {
		return domain.PaymentIntent{}, MapStoreError(err, "payment intent")
	}
	if intent.Status != domain.StatusRequiresAction {
		return domain.PaymentIntent{}, Conflict("payment intent does not require an additional action")
	}
	attempt, method, err := s.loadActiveAttempt(intent)
	if err != nil {
		return domain.PaymentIntent{}, err
	}

	intent.AuthenticationDone = true
	intent.NextAction = nil
	attempt.Status = domain.AttemptAuthenticated
	attempt.UpdatedAt = s.now().UTC()
	if intent.ConfirmationMethod == domain.ConfirmationManual {
		intent.Status = domain.StatusRequiresConfirmation
		return s.savePaymentState(intent, &attempt, "")
	}
	// Record the completed customer action before making another external call.
	if err := s.repo.SavePaymentState(intent, &attempt, nil); err != nil {
		return domain.PaymentIntent{}, Internal("could not persist completed authentication")
	}
	return s.authorize(ctx, intent, attempt, method)
}

func (s *PaymentService) authorize(ctx context.Context, intent domain.PaymentIntent, attempt domain.PaymentAttempt, method domain.PaymentMethod) (domain.PaymentIntent, error) {
	var captured *domain.Capture
	var captureJournal *domain.LedgerJournalEntry
	result, err := s.processor.Authorize(ctx, processor.AuthorizationRequest{
		PaymentIntentID: intent.ID,
		PaymentMethod:   method,
		Amount:          intent.Amount,
		Currency:        intent.Currency,
		Authenticated:   intent.AuthenticationDone,
	})
	if err != nil {
		return domain.PaymentIntent{}, Internal("processor authorization call failed")
	}

	attempt.UpdatedAt = s.now().UTC()
	intent.UpdatedAt = s.now().UTC()
	intent.NextAction = nil

	switch result.Outcome {
	case processor.OutcomeRequiresAction:
		intent.Status = domain.StatusRequiresAction
		intent.NextAction = &domain.NextAction{Type: "simulated_3ds", Description: "Complete the simulated card authentication to continue."}
		attempt.Status = domain.AttemptRequiresAction
	case processor.OutcomeDeclined:
		intent.Status = domain.StatusRequiresPaymentMethod
		intent.LastPaymentError = &domain.PaymentError{Code: result.FailureCode, Message: result.FailureMessage}
		intent.AuthenticationDone = false
		intent.ActiveAttemptID = ""
		attempt.Status = domain.AttemptDeclined
		attempt.FailureCode = result.FailureCode
		attempt.FailureMessage = result.FailureMessage
	case processor.OutcomeUnknown:
		// A timeout/ambiguous response is not a decline. Keep the intent in
		// processing until a later reconciliation feature resolves the outcome.
		intent.Status = domain.StatusProcessing
		attempt.Status = domain.AttemptOutcomeUnknown
		attempt.ProcessorReference = result.ProcessorReference
	case processor.OutcomeAuthorized:
		intent.AuthorizationID = result.AuthorizationID
		intent.AmountCapturable = intent.Amount
		attempt.ProcessorReference = result.ProcessorReference
		attempt.Status = domain.AttemptAuthorized
		if intent.CaptureMethod == domain.CaptureManual {
			intent.Status = domain.StatusRequiresCapture
		} else {
			captureResult, captureErr := s.processor.Capture(ctx, processor.CaptureRequest{
				IdempotencyKey:  intent.ID + "/capture/1",
				PaymentIntentID: intent.ID,
				AuthorizationID: result.AuthorizationID,
				Amount:          intent.Amount,
				Currency:        intent.Currency,
			})
			if captureErr != nil {
				// Authorization is known, but capture outcome is not. Do not
				// pretend the payment succeeded; reconciliation is needed.
				intent.Status = domain.StatusProcessing
				attempt.Status = domain.AttemptOutcomeUnknown
			} else {
				intent.Status = domain.StatusSucceeded
				intent.AmountReceived = intent.Amount
				intent.AmountCapturable = 0
				attempt.Status = domain.AttemptCaptured
				attempt.ProcessorReference = captureResult.ProcessorReference
				captureRecord, journal := s.buildCaptureAccounting(intent, captureResult, intent.Amount)
				captured = &captureRecord
				captureJournal = &journal
			}
		}
	default:
		return domain.PaymentIntent{}, Internal("processor returned an unsupported authorization outcome")
	}

	eventType := ""
	switch result.Outcome {
	case processor.OutcomeRequiresAction:
		eventType = "payment_intent.requires_action"
	case processor.OutcomeDeclined:
		eventType = "payment_intent.payment_failed"
	case processor.OutcomeUnknown:
		eventType = "payment_intent.processing"
	case processor.OutcomeAuthorized:
		if intent.Status == domain.StatusRequiresCapture {
			eventType = "payment_intent.amount_capturable_updated"
		} else if intent.Status == domain.StatusSucceeded {
			eventType = "payment_intent.succeeded"
		} else {
			eventType = "payment_intent.processing"
		}
	}
	if captured != nil && captureJournal != nil {
		return s.saveCapturedPaymentState(intent, &attempt, eventType, *captured, *captureJournal)
	}
	return s.savePaymentState(intent, &attempt, eventType)
}

func (s *PaymentService) Capture(ctx context.Context, intentID string, amountToCapture int64) (domain.PaymentIntent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	intent, err := s.repo.GetPaymentIntent(intentID)
	if err != nil {
		return domain.PaymentIntent{}, MapStoreError(err, "payment intent")
	}
	if intent.Status != domain.StatusRequiresCapture {
		return domain.PaymentIntent{}, Conflict("only an authorized payment intent can be captured")
	}
	if amountToCapture == 0 {
		amountToCapture = intent.AmountCapturable
	}
	if amountToCapture <= 0 || amountToCapture > intent.AmountCapturable {
		return domain.PaymentIntent{}, BadRequest("amount_to_capture must be greater than zero and no more than amount_capturable")
	}

	result, err := s.processor.Capture(ctx, processor.CaptureRequest{
		IdempotencyKey:  intent.ID + "/capture/1",
		PaymentIntentID: intent.ID,
		AuthorizationID: intent.AuthorizationID,
		Amount:          amountToCapture,
		Currency:        intent.Currency,
	})
	if err != nil {
		return domain.PaymentIntent{}, Internal("processor capture call failed")
	}

	intent.Status = domain.StatusSucceeded
	intent.AmountReceived = amountToCapture
	// This first version models a single final capture. Any uncaptured
	// remainder is released rather than left available for a second capture.
	intent.AmountCapturable = 0
	intent.UpdatedAt = s.now().UTC()

	attempt, _, err := s.loadActiveAttempt(intent)
	if err != nil {
		return domain.PaymentIntent{}, err
	}
	attempt.Status = domain.AttemptCaptured
	attempt.ProcessorReference = result.ProcessorReference
	attempt.UpdatedAt = s.now().UTC()
	captureRecord, journal := s.buildCaptureAccounting(intent, result, amountToCapture)
	return s.saveCapturedPaymentState(intent, &attempt, "payment_intent.succeeded", captureRecord, journal)
}

func (s *PaymentService) Cancel(intentID string) (domain.PaymentIntent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	intent, err := s.repo.GetPaymentIntent(intentID)
	if err != nil {
		return domain.PaymentIntent{}, MapStoreError(err, "payment intent")
	}
	if !intent.CanCancel() {
		return domain.PaymentIntent{}, Conflict(fmt.Sprintf("cannot cancel a payment intent in status %q", intent.Status))
	}
	now := s.now().UTC()
	intent.Status = domain.StatusCanceled
	intent.AmountCapturable = 0
	intent.NextAction = nil
	intent.CanceledAt = &now
	intent.UpdatedAt = now
	return s.savePaymentState(intent, nil, "payment_intent.canceled")
}

func (s *PaymentService) ListAttempts(intentID string) ([]domain.PaymentAttempt, error) {
	attempts, err := s.repo.ListAttempts(intentID)
	if err != nil {
		return nil, MapStoreError(err, "payment intent")
	}
	return attempts, nil
}

func (s *PaymentService) loadActiveAttempt(intent domain.PaymentIntent) (domain.PaymentAttempt, domain.PaymentMethod, error) {
	if intent.ActiveAttemptID == "" {
		return domain.PaymentAttempt{}, domain.PaymentMethod{}, Conflict("no active payment attempt exists")
	}
	attempts, err := s.repo.ListAttempts(intent.ID)
	if err != nil {
		return domain.PaymentAttempt{}, domain.PaymentMethod{}, Internal("could not load payment attempts")
	}
	for _, attempt := range attempts {
		if attempt.ID == intent.ActiveAttemptID {
			method, methodErr := s.repo.GetPaymentMethod(attempt.PaymentMethodID)
			if methodErr != nil {
				return domain.PaymentAttempt{}, domain.PaymentMethod{}, Internal("active payment method is missing")
			}
			return attempt, method, nil
		}
	}
	return domain.PaymentAttempt{}, domain.PaymentMethod{}, Conflict("active payment attempt was not found")
}

func (s *PaymentService) buildCaptureAccounting(intent domain.PaymentIntent, result processor.CaptureResult, amount int64) (domain.Capture, domain.LedgerJournalEntry) {
	capturedAt := s.now().UTC()
	fee := calculateProcessingFee(amount, s.processingFeeBPS)
	captureID := result.CaptureID
	if captureID == "" {
		captureID = newID("cap")
	}
	capture := domain.Capture{
		ID: captureID, PaymentIntentID: intent.ID, MerchantID: intent.MerchantID,
		ProcessorCaptureID: result.CaptureID, ProcessorReference: result.ProcessorReference,
		Amount: amount, FeeAmount: fee, NetAmount: amount - fee,
		Currency: intent.Currency, CapturedAt: capturedAt,
	}
	lines := []domain.LedgerLine{
		{AccountCode: domain.AccountProcessorClearing, OwnerID: domain.SystemOwnerID, Debit: amount},
	}
	if capture.NetAmount > 0 {
		lines = append(lines, domain.LedgerLine{AccountCode: domain.AccountMerchantPending, OwnerID: intent.MerchantID, Credit: capture.NetAmount})
	}
	if fee > 0 {
		lines = append(lines, domain.LedgerLine{AccountCode: domain.AccountProcessingFeeRevenue, OwnerID: domain.SystemOwnerID, Credit: fee})
	}
	journal := domain.LedgerJournalEntry{
		ID: newID("je"), MerchantID: intent.MerchantID, ReferenceType: "capture",
		ReferenceID: capture.ID, Currency: intent.Currency,
		Description: "Captured payment and allocated processing fee",
		Lines:       lines, CreatedAt: capturedAt,
	}
	return capture, journal
}

func calculateProcessingFee(amount, basisPoints int64) int64 {
	if amount <= 0 || basisPoints <= 0 {
		return 0
	}
	// Quotient/remainder arithmetic avoids overflowing amount*basisPoints.
	whole := (amount / 10000) * basisPoints
	remainder := ((amount%10000)*basisPoints + 5000) / 10000 // half-up rounding
	return whole + remainder
}

func (s *PaymentService) saveCapturedPaymentState(intent domain.PaymentIntent, attempt *domain.PaymentAttempt, eventType string, capture domain.Capture, journal domain.LedgerJournalEntry) (domain.PaymentIntent, error) {
	intent.UpdatedAt = s.now().UTC()
	event := s.newPaymentEvent(eventType, intent)
	if err := s.repo.SaveCapturedPaymentState(intent, attempt, event, capture, journal); err != nil {
		return domain.PaymentIntent{}, Internal("could not save captured payment and ledger journal")
	}
	return intent.Clone(), nil
}

func (s *PaymentService) savePaymentState(intent domain.PaymentIntent, attempt *domain.PaymentAttempt, eventType string) (domain.PaymentIntent, error) {
	intent.UpdatedAt = s.now().UTC()
	var event *domain.OutboxEvent
	if eventType != "" {
		created := s.newPaymentEvent(eventType, intent)
		event = &created
	}
	if err := s.repo.SavePaymentState(intent, attempt, event); err != nil {
		return domain.PaymentIntent{}, Internal("could not save payment state and event")
	}
	return intent.Clone(), nil
}

func (s *PaymentService) newPaymentEvent(eventType string, intent domain.PaymentIntent) domain.OutboxEvent {
	createdAt := s.now().UTC()
	eventID := newID("evt")
	paymentIntentJSON, _ := json.Marshal(intent)
	payload, _ := json.Marshal(struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Type    string `json:"type"`
		Created int64  `json:"created"`
		Data    struct {
			Object json.RawMessage `json:"object"`
		} `json:"data"`
	}{
		ID: eventID, Object: "event", Type: eventType, Created: createdAt.Unix(),
		Data: struct {
			Object json.RawMessage `json:"object"`
		}{Object: paymentIntentJSON},
	})
	return domain.OutboxEvent{
		ID: eventID, Type: eventType, AggregateID: intent.ID,
		Payload: payload, Status: domain.OutboxPending,
		AvailableAt: createdAt, CreatedAt: createdAt,
	}
}

func newID(prefix string) string {
	// IDs are opaque identifiers for this local simulator. The random suffix
	// avoids relying on timestamps for uniqueness.
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic("crypto/rand unavailable: " + err.Error())
	}
	return prefix + "_" + hex.EncodeToString(raw[:])
}
