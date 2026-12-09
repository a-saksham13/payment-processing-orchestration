package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/example/payrail/internal/domain"
	"github.com/example/payrail/internal/processor"
	"github.com/example/payrail/internal/store"
)

const (
	// A processor operation persisted before the network call is not eligible
	// for recovery until this grace period expires. It prevents the reconciler
	// from racing the live API request while still recovering crashed requests.
	processorOperationGrace  = 30 * time.Second
	reconciliationRetryDelay = 5 * time.Second
)

type PaymentService struct {
	repo             store.Repository
	processor        processor.PaymentProcessor
	processingFeeBPS int64
	now              func() time.Time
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
	intent := domain.PaymentIntent{
		Version:            1,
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
	intent, err = s.savePaymentState(intent, &attempt, "")
	if err != nil {
		return domain.PaymentIntent{}, err
	}
	return s.authorize(ctx, intent, attempt, method)
}

func (s *PaymentService) authorize(ctx context.Context, intent domain.PaymentIntent, attempt domain.PaymentAttempt, method domain.PaymentMethod) (domain.PaymentIntent, error) {
	// Persist the operation as processing before crossing the process boundary
	// into the external processor. A hard crash after this commit is therefore
	// discoverable by the reconciliation worker.
	previousStatus := intent.Status
	intent.Status = domain.StatusProcessing
	intent.PendingCaptureAmount = 0
	intent.NextAction = nil
	intent.UpdatedAt = s.now().UTC()
	intent.ReconcileAfter = intent.UpdatedAt.Add(processorOperationGrace)
	attempt.Status = domain.AttemptPending
	attempt.UpdatedAt = intent.UpdatedAt
	eventType := ""
	if previousStatus != domain.StatusProcessing {
		eventType = "payment_intent.processing"
	}
	var saveErr error
	intent, saveErr = s.savePaymentState(intent, &attempt, eventType)
	if saveErr != nil {
		return domain.PaymentIntent{}, saveErr
	}

	result, err := s.processor.Authorize(ctx, processor.AuthorizationRequest{
		IdempotencyKey:  attempt.ID,
		PaymentIntentID: intent.ID,
		PaymentMethod:   method,
		Amount:          intent.Amount,
		Currency:        intent.Currency,
		Authenticated:   intent.AuthenticationDone,
	})
	if err != nil {
		// The initial processing record already exists. Update the attempt's
		// outcome to unknown without creating a duplicate processing event.
		intent.UpdatedAt = s.now().UTC()
		intent.ReconcileAfter = intent.UpdatedAt
		attempt.Status = domain.AttemptOutcomeUnknown
		attempt.ProcessorReference = result.ProcessorReference
		attempt.UpdatedAt = intent.UpdatedAt
		updated, saveErr := s.savePaymentState(intent, &attempt, "")
		if saveErr != nil {
			return domain.PaymentIntent{}, saveErr
		}
		return updated, nil
	}
	return s.applyAuthorizationResult(ctx, intent, attempt, result)
}

// applyAuthorizationResult turns the processor's authoritative authorization
// result into a PayRail state transition. It is shared by the normal request
// path and the reconciliation path so both produce identical accounting/events.
func (s *PaymentService) applyAuthorizationResult(ctx context.Context, intent domain.PaymentIntent, attempt domain.PaymentAttempt, result processor.AuthorizationResult) (domain.PaymentIntent, error) {
	attempt.UpdatedAt = s.now().UTC()
	intent.UpdatedAt = attempt.UpdatedAt
	intent.NextAction = nil

	switch result.Outcome {
	case processor.OutcomeRequiresAction:
		intent.Status = domain.StatusRequiresAction
		intent.ReconcileAfter = time.Time{}
		intent.NextAction = &domain.NextAction{Type: "simulated_3ds", Description: "Complete the simulated card authentication to continue."}
		attempt.Status = domain.AttemptRequiresAction
		return s.savePaymentState(intent, &attempt, "payment_intent.requires_action")
	case processor.OutcomeDeclined:
		intent.Status = domain.StatusRequiresPaymentMethod
		intent.ReconcileAfter = time.Time{}
		intent.LastPaymentError = &domain.PaymentError{Code: result.FailureCode, Message: result.FailureMessage}
		intent.AuthenticationDone = false
		intent.ActiveAttemptID = ""
		intent.PendingCaptureAmount = 0
		attempt.Status = domain.AttemptDeclined
		attempt.FailureCode = result.FailureCode
		attempt.FailureMessage = result.FailureMessage
		return s.savePaymentState(intent, &attempt, "payment_intent.payment_failed")
	case processor.OutcomeUnknown:
		intent.Status = domain.StatusProcessing
		intent.ReconcileAfter = intent.UpdatedAt
		attempt.Status = domain.AttemptOutcomeUnknown
		attempt.ProcessorReference = result.ProcessorReference
		return s.savePaymentState(intent, &attempt, "")
	case processor.OutcomeAuthorized:
		intent.AuthorizationID = result.AuthorizationID
		intent.AmountCapturable = intent.Amount
		attempt.ProcessorReference = result.ProcessorReference
		attempt.Status = domain.AttemptAuthorized
		if intent.CaptureMethod == domain.CaptureManual {
			intent.Status = domain.StatusRequiresCapture
			intent.ReconcileAfter = time.Time{}
			intent.PendingCaptureAmount = 0
			return s.savePaymentState(intent, &attempt, "payment_intent.amount_capturable_updated")
		}
		return s.captureAuthorizedPayment(ctx, intent, attempt, intent.Amount)
	default:
		return domain.PaymentIntent{}, Internal("processor returned an unsupported authorization outcome")
	}
}

// captureAuthorizedPayment persists the exact capture operation before calling
// the processor. This closes the crash window between the external operation
// and the local state update, including partial manual captures.
func (s *PaymentService) captureAuthorizedPayment(ctx context.Context, intent domain.PaymentIntent, attempt domain.PaymentAttempt, amount int64) (domain.PaymentIntent, error) {
	previousStatus := intent.Status
	intent.Status = domain.StatusProcessing
	intent.PendingCaptureAmount = amount
	intent.UpdatedAt = s.now().UTC()
	intent.ReconcileAfter = intent.UpdatedAt.Add(processorOperationGrace)
	attempt.Status = domain.AttemptAuthorized
	attempt.UpdatedAt = intent.UpdatedAt
	eventType := ""
	if previousStatus != domain.StatusProcessing {
		eventType = "payment_intent.processing"
	}
	var saveErr error
	intent, saveErr = s.savePaymentState(intent, &attempt, eventType)
	if saveErr != nil {
		return domain.PaymentIntent{}, saveErr
	}

	result, err := s.processor.Capture(ctx, processor.CaptureRequest{
		IdempotencyKey:  intent.ID + "/capture/1",
		PaymentIntentID: intent.ID,
		AuthorizationID: intent.AuthorizationID,
		Amount:          amount,
		Currency:        intent.Currency,
	})
	if err != nil {
		intent.UpdatedAt = s.now().UTC()
		intent.ReconcileAfter = intent.UpdatedAt
		attempt.Status = domain.AttemptOutcomeUnknown
		attempt.UpdatedAt = intent.UpdatedAt
		updated, saveErr := s.savePaymentState(intent, &attempt, "")
		if saveErr != nil {
			return domain.PaymentIntent{}, saveErr
		}
		return updated, nil
	}
	return s.completeCapturedPayment(intent, attempt, amount, result)
}

func (s *PaymentService) completeCapturedPayment(intent domain.PaymentIntent, attempt domain.PaymentAttempt, amount int64, result processor.CaptureResult) (domain.PaymentIntent, error) {
	now := s.now().UTC()
	intent.Status = domain.StatusSucceeded
	intent.AmountReceived = amount
	intent.AmountCapturable = 0
	intent.PendingCaptureAmount = 0
	intent.UpdatedAt = now
	intent.ReconcileAfter = time.Time{}
	attempt.Status = domain.AttemptCaptured
	attempt.ProcessorReference = result.ProcessorReference
	attempt.UpdatedAt = now
	captureRecord, journal := s.buildCaptureAccounting(intent, result, amount)
	return s.saveCapturedPaymentState(intent, &attempt, "payment_intent.succeeded", captureRecord, journal)
}

// ReconcileProcessingIntent looks up a payment operation whose original
// processor response was ambiguous. It returns resolved=false when the
// processor has no authoritative result yet.
func (s *PaymentService) ReconcileProcessingIntent(ctx context.Context, intentID string) (bool, error) {
	intent, err := s.repo.GetPaymentIntent(intentID)
	if err != nil {
		return false, MapStoreError(err, "payment intent")
	}
	if intent.Status != domain.StatusProcessing {
		return false, nil
	}
	attempt, method, err := s.loadActiveAttempt(intent)
	if err != nil {
		return false, err
	}

	if intent.AuthorizationID == "" {
		lookup, lookupErr := s.processor.LookupAuthorization(ctx, attempt.ID)
		if lookupErr != nil {
			intent.ReconcileAfter = s.now().UTC().Add(reconciliationRetryDelay)
			intent.UpdatedAt = s.now().UTC()
			if _, saveErr := s.savePaymentState(intent, nil, ""); saveErr != nil {
				return false, saveErr
			}
			return false, Internal("could not look up processor authorization")
		}
		result := lookup.Result
		if !lookup.Found {
			// No record means the process may have crashed after persisting the
			// operation but before sending it. Re-submit the same request with
			// the same idempotency key; a provider must deduplicate that key.
			result, err = s.processor.Authorize(ctx, processor.AuthorizationRequest{
				IdempotencyKey: attempt.ID, PaymentIntentID: intent.ID,
				PaymentMethod: method, Amount: intent.Amount,
				Currency: intent.Currency, Authenticated: intent.AuthenticationDone,
			})
			if err != nil {
				intent.UpdatedAt = s.now().UTC()
				intent.ReconcileAfter = intent.UpdatedAt.Add(reconciliationRetryDelay)
				attempt.Status = domain.AttemptOutcomeUnknown
				attempt.UpdatedAt = intent.UpdatedAt
				if _, saveErr := s.savePaymentState(intent, &attempt, ""); saveErr != nil {
					return false, saveErr
				}
				return false, Internal("authorization retry outcome remains unknown")
			}
		}
		updated, applyErr := s.applyAuthorizationResult(ctx, intent, attempt, result)
		if applyErr != nil {
			return false, applyErr
		}
		// Authorization may be recovered while its following automatic capture
		// remains uncertain. A later pass resolves that separate operation.
		return updated.Status != domain.StatusProcessing, nil
	}

	amount := intent.PendingCaptureAmount
	if amount <= 0 {
		// Compatibility fallback for records created before pending capture
		// amounts were persisted. New operations always store this explicitly.
		amount = intent.AmountCapturable
		if amount <= 0 && intent.CaptureMethod == domain.CaptureAutomatic {
			amount = intent.Amount
		}
	}
	if amount <= 0 {
		return false, nil
	}

	lookup, lookupErr := s.processor.LookupCapture(ctx, intent.ID+"/capture/1")
	if lookupErr != nil {
		intent.UpdatedAt = s.now().UTC()
		intent.ReconcileAfter = intent.UpdatedAt.Add(reconciliationRetryDelay)
		if _, saveErr := s.savePaymentState(intent, nil, ""); saveErr != nil {
			return false, saveErr
		}
		return false, Internal("could not look up processor capture")
	}
	var captureResult processor.CaptureResult
	if lookup.Found {
		if lookup.Request.PaymentIntentID != intent.ID || lookup.Request.AuthorizationID != intent.AuthorizationID || lookup.Request.Amount != amount {
			return false, Conflict("processor capture lookup does not match the local payment intent")
		}
		captureResult = lookup.Result
	} else {
		// The processor may not have received the original capture request.
		// Re-submit the persisted amount using the same stable operation key.
		captureResult, err = s.processor.Capture(ctx, processor.CaptureRequest{
			IdempotencyKey: intent.ID + "/capture/1", PaymentIntentID: intent.ID,
			AuthorizationID: intent.AuthorizationID, Amount: amount, Currency: intent.Currency,
		})
		if err != nil {
			intent.UpdatedAt = s.now().UTC()
			intent.ReconcileAfter = intent.UpdatedAt.Add(reconciliationRetryDelay)
			attempt.Status = domain.AttemptOutcomeUnknown
			attempt.UpdatedAt = intent.UpdatedAt
			if _, saveErr := s.savePaymentState(intent, &attempt, ""); saveErr != nil {
				return false, saveErr
			}
			return false, Internal("capture retry outcome remains unknown")
		}
	}
	_, err = s.completeCapturedPayment(intent, attempt, amount, captureResult)
	return err == nil, err
}

func (s *PaymentService) Capture(ctx context.Context, intentID string, amountToCapture int64) (domain.PaymentIntent, error) {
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
	attempt, _, err := s.loadActiveAttempt(intent)
	if err != nil {
		return domain.PaymentIntent{}, err
	}
	return s.captureAuthorizedPayment(ctx, intent, attempt, amountToCapture)
}

func (s *PaymentService) Cancel(intentID string) (domain.PaymentIntent, error) {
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
	expectedVersion := normalizedPaymentVersion(intent.Version)
	if err := s.repo.SaveCapturedPaymentState(intent, attempt, event, capture, journal); err != nil {
		return domain.PaymentIntent{}, MapStoreError(err, "payment intent capture")
	}
	intent.Version = expectedVersion + 1
	return intent.Clone(), nil
}

func (s *PaymentService) savePaymentState(intent domain.PaymentIntent, attempt *domain.PaymentAttempt, eventType string) (domain.PaymentIntent, error) {
	intent.UpdatedAt = s.now().UTC()
	var event *domain.OutboxEvent
	if eventType != "" {
		created := s.newPaymentEvent(eventType, intent)
		event = &created
	}
	expectedVersion := normalizedPaymentVersion(intent.Version)
	if err := s.repo.SavePaymentState(intent, attempt, event); err != nil {
		return domain.PaymentIntent{}, MapStoreError(err, "payment intent")
	}
	intent.Version = expectedVersion + 1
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

func normalizedPaymentVersion(version int64) int64 {
	if version < 1 {
		return 1
	}
	return version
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
