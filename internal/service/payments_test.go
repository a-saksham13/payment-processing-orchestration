package service

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/example/payrail/internal/domain"
	"github.com/example/payrail/internal/processor"
	"github.com/example/payrail/internal/store"
)

func newTestService() *PaymentService {
	return NewPaymentService(store.NewMemoryRepository(), processor.NewSimulatedProcessor())
}

func createIntentAndMethod(t *testing.T, svc *PaymentService, capture domain.CaptureMethod, confirmation domain.ConfirmationMethod, scenario domain.TestScenario) (domain.PaymentIntent, domain.PaymentMethod) {
	t.Helper()
	method, err := svc.CreatePaymentMethod("cus_test", domain.PaymentMethodCard, scenario)
	if err != nil {
		t.Fatalf("CreatePaymentMethod() error = %v", err)
	}
	intent, err := svc.CreatePaymentIntent(49900, "inr", "cus_test", capture, confirmation)
	if err != nil {
		t.Fatalf("CreatePaymentIntent() error = %v", err)
	}
	return intent, method
}

func TestAutomaticCaptureSucceeds(t *testing.T) {
	svc := newTestService()
	intent, method := createIntentAndMethod(t, svc, domain.CaptureAutomatic, domain.ConfirmationAutomatic, domain.ScenarioSuccess)

	got, err := svc.Confirm(context.Background(), intent.ID, method.ID)
	if err != nil {
		t.Fatalf("Confirm() error = %v", err)
	}
	if got.Status != domain.StatusSucceeded {
		t.Fatalf("status = %q, want %q", got.Status, domain.StatusSucceeded)
	}
	if got.AmountReceived != 49900 || got.AmountCapturable != 0 {
		t.Fatalf("unexpected amounts: received=%d capturable=%d", got.AmountReceived, got.AmountCapturable)
	}
	attempts, err := svc.ListAttempts(intent.ID)
	if err != nil || len(attempts) != 1 || attempts[0].Status != domain.AttemptCaptured {
		t.Fatalf("unexpected attempts: %#v, error: %v", attempts, err)
	}
}

func TestManualCaptureSupportsSinglePartialCapture(t *testing.T) {
	svc := newTestService()
	intent, method := createIntentAndMethod(t, svc, domain.CaptureManual, domain.ConfirmationAutomatic, domain.ScenarioSuccess)

	authorized, err := svc.Confirm(context.Background(), intent.ID, method.ID)
	if err != nil {
		t.Fatalf("Confirm() error = %v", err)
	}
	if authorized.Status != domain.StatusRequiresCapture || authorized.AmountCapturable != 49900 {
		t.Fatalf("unexpected authorization state: %#v", authorized)
	}

	captured, err := svc.Capture(context.Background(), intent.ID, 42000)
	if err != nil {
		t.Fatalf("Capture() error = %v", err)
	}
	if captured.Status != domain.StatusSucceeded || captured.AmountReceived != 42000 || captured.AmountCapturable != 0 {
		t.Fatalf("unexpected capture state: %#v", captured)
	}
}

func TestDeclinedAttemptCanRetryWithAnotherPaymentMethod(t *testing.T) {
	svc := newTestService()
	intent, declinedMethod := createIntentAndMethod(t, svc, domain.CaptureAutomatic, domain.ConfirmationAutomatic, domain.ScenarioDecline)

	declined, err := svc.Confirm(context.Background(), intent.ID, declinedMethod.ID)
	if err != nil {
		t.Fatalf("Confirm() error = %v", err)
	}
	if declined.Status != domain.StatusRequiresPaymentMethod || declined.LastPaymentError == nil {
		t.Fatalf("expected retryable decline, got %#v", declined)
	}

	successMethod, err := svc.CreatePaymentMethod("cus_test", domain.PaymentMethodCard, domain.ScenarioSuccess)
	if err != nil {
		t.Fatalf("CreatePaymentMethod() error = %v", err)
	}
	succeeded, err := svc.Confirm(context.Background(), intent.ID, successMethod.ID)
	if err != nil {
		t.Fatalf("retry Confirm() error = %v", err)
	}
	if succeeded.Status != domain.StatusSucceeded {
		t.Fatalf("status = %q, want succeeded", succeeded.Status)
	}
	attempts, err := svc.ListAttempts(intent.ID)
	if err != nil || len(attempts) != 2 {
		t.Fatalf("expected two attempts, got %d, error %v", len(attempts), err)
	}
}

func TestAutomaticConfirmationCompletesSimulatedAuthentication(t *testing.T) {
	svc := newTestService()
	intent, method := createIntentAndMethod(t, svc, domain.CaptureAutomatic, domain.ConfirmationAutomatic, domain.ScenarioRequiresAction)

	needsAction, err := svc.Confirm(context.Background(), intent.ID, method.ID)
	if err != nil {
		t.Fatalf("Confirm() error = %v", err)
	}
	if needsAction.Status != domain.StatusRequiresAction || needsAction.NextAction == nil {
		t.Fatalf("expected requires_action, got %#v", needsAction)
	}

	completed, err := svc.CompleteAction(context.Background(), intent.ID)
	if err != nil {
		t.Fatalf("CompleteAction() error = %v", err)
	}
	if completed.Status != domain.StatusSucceeded {
		t.Fatalf("status = %q, want succeeded", completed.Status)
	}
	attempts, err := svc.ListAttempts(intent.ID)
	if err != nil || len(attempts) != 1 || attempts[0].AttemptNumber != 1 {
		t.Fatalf("authentication should continue the same attempt: %#v, err=%v", attempts, err)
	}
}

func TestManualConfirmationRequiresServerConfirmationAfterAuthentication(t *testing.T) {
	svc := newTestService()
	intent, method := createIntentAndMethod(t, svc, domain.CaptureManual, domain.ConfirmationManual, domain.ScenarioRequiresAction)

	needsAction, err := svc.Confirm(context.Background(), intent.ID, method.ID)
	if err != nil || needsAction.Status != domain.StatusRequiresAction {
		t.Fatalf("initial Confirm() = %#v, error = %v", needsAction, err)
	}
	ready, err := svc.CompleteAction(context.Background(), intent.ID)
	if err != nil || ready.Status != domain.StatusRequiresConfirmation {
		t.Fatalf("CompleteAction() = %#v, error = %v", ready, err)
	}
	authorized, err := svc.Confirm(context.Background(), intent.ID, method.ID)
	if err != nil || authorized.Status != domain.StatusRequiresCapture {
		t.Fatalf("re-confirmation = %#v, error = %v", authorized, err)
	}
	attempts, err := svc.ListAttempts(intent.ID)
	if err != nil || len(attempts) != 1 {
		t.Fatalf("expected one attempt through authentication and re-confirmation, got %#v", attempts)
	}
}

func TestAmbiguousProcessorOutcomeIsNotTreatedAsDecline(t *testing.T) {
	svc := newTestService()
	intent, method := createIntentAndMethod(t, svc, domain.CaptureAutomatic, domain.ConfirmationAutomatic, domain.ScenarioAmbiguous)

	got, err := svc.Confirm(context.Background(), intent.ID, method.ID)
	if err != nil {
		t.Fatalf("Confirm() error = %v", err)
	}
	if got.Status != domain.StatusProcessing {
		t.Fatalf("status = %q, want processing", got.Status)
	}
	if got.LastPaymentError != nil {
		t.Fatalf("ambiguous result must not be represented as a decline: %#v", got.LastPaymentError)
	}
	attempts, err := svc.ListAttempts(intent.ID)
	if err != nil || len(attempts) != 1 || attempts[0].Status != domain.AttemptOutcomeUnknown {
		t.Fatalf("unexpected attempts: %#v, error: %v", attempts, err)
	}
}

func TestCaptureRejectsAmountAboveAuthorizedAmount(t *testing.T) {
	svc := newTestService()
	intent, method := createIntentAndMethod(t, svc, domain.CaptureManual, domain.ConfirmationAutomatic, domain.ScenarioSuccess)
	if _, err := svc.Confirm(context.Background(), intent.ID, method.ID); err != nil {
		t.Fatalf("Confirm() error = %v", err)
	}
	if _, err := svc.Capture(context.Background(), intent.ID, 49901); err == nil {
		t.Fatal("Capture() expected an error for amount above amount_capturable")
	}
}

func TestCannotCancelSucceededPayment(t *testing.T) {
	svc := newTestService()
	intent, method := createIntentAndMethod(t, svc, domain.CaptureAutomatic, domain.ConfirmationAutomatic, domain.ScenarioSuccess)
	if _, err := svc.Confirm(context.Background(), intent.ID, method.ID); err != nil {
		t.Fatalf("Confirm() error = %v", err)
	}
	if _, err := svc.Cancel(intent.ID); err == nil {
		t.Fatal("Cancel() expected a conflict for succeeded payment")
	}
}

func TestManualConfirmationCannotSwitchPaymentMethodMidAttempt(t *testing.T) {
	svc := newTestService()
	intent, firstMethod := createIntentAndMethod(t, svc, domain.CaptureManual, domain.ConfirmationManual, domain.ScenarioRequiresAction)

	if _, err := svc.Confirm(context.Background(), intent.ID, firstMethod.ID); err != nil {
		t.Fatalf("initial Confirm() error = %v", err)
	}
	if _, err := svc.CompleteAction(context.Background(), intent.ID); err != nil {
		t.Fatalf("CompleteAction() error = %v", err)
	}

	secondMethod, err := svc.CreatePaymentMethod("cus_test", domain.PaymentMethodCard, domain.ScenarioSuccess)
	if err != nil {
		t.Fatalf("CreatePaymentMethod() error = %v", err)
	}
	if _, err := svc.Confirm(context.Background(), intent.ID, secondMethod.ID); err == nil {
		t.Fatal("Confirm() expected a conflict when switching payment methods during an active attempt")
	}
}

func TestPaymentLifecycleWritesOutboxEvents(t *testing.T) {
	repository := store.NewMemoryRepository()
	svc := NewPaymentService(repository, processor.NewSimulatedProcessor())
	intent, method := createIntentAndMethod(t, svc, domain.CaptureManual, domain.ConfirmationAutomatic, domain.ScenarioSuccess)

	if _, err := svc.Confirm(context.Background(), intent.ID, method.ID); err != nil {
		t.Fatalf("Confirm() error = %v", err)
	}
	if _, err := svc.Capture(context.Background(), intent.ID, 42000); err != nil {
		t.Fatalf("Capture() error = %v", err)
	}

	events, err := repository.ListOutboxEvents(20)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"payment_intent.created",
		"payment_intent.processing",
		"payment_intent.amount_capturable_updated",
		"payment_intent.processing",
		"payment_intent.succeeded",
	}
	if len(events) != len(want) {
		t.Fatalf("got %d events, want %d: %#v", len(events), len(want), events)
	}
	for i, event := range events {
		if event.Type != want[i] {
			t.Errorf("event %d type = %q, want %q", i, event.Type, want[i])
		}
		if event.AggregateID != intent.ID {
			t.Errorf("event %d aggregate = %q, want %q", i, event.AggregateID, intent.ID)
		}
	}
	var envelope struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		Data struct {
			Object struct {
				Status         domain.PaymentIntentStatus `json:"status"`
				AmountReceived int64                      `json:"amount_received"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(events[4].Payload, &envelope); err != nil {
		t.Fatalf("could not decode succeeded event: %v", err)
	}
	if envelope.ID != events[4].ID || envelope.Type != "payment_intent.succeeded" ||
		envelope.Data.Object.Status != domain.StatusSucceeded || envelope.Data.Object.AmountReceived != 42000 {
		t.Fatalf("succeeded event did not contain the final PaymentIntent snapshot: %#v", envelope)
	}
}

func TestDeclinedPaymentEmitsFailureEvent(t *testing.T) {
	repository := store.NewMemoryRepository()
	svc := NewPaymentService(repository, processor.NewSimulatedProcessor())
	intent, method := createIntentAndMethod(t, svc, domain.CaptureAutomatic, domain.ConfirmationAutomatic, domain.ScenarioDecline)
	if _, err := svc.Confirm(context.Background(), intent.ID, method.ID); err != nil {
		t.Fatalf("Confirm() error = %v", err)
	}
	events, err := repository.ListOutboxEvents(10)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"payment_intent.created", "payment_intent.processing", "payment_intent.payment_failed"}
	if len(events) != len(want) {
		t.Fatalf("got %d events, want %d", len(events), len(want))
	}
	for i := range want {
		if events[i].Type != want[i] {
			t.Errorf("event %d = %q, want %q", i, events[i].Type, want[i])
		}
	}
}

func TestAuthenticationAndCancellationEmitEvents(t *testing.T) {
	repository := store.NewMemoryRepository()
	svc := NewPaymentService(repository, processor.NewSimulatedProcessor())
	intent, method := createIntentAndMethod(t, svc, domain.CaptureAutomatic, domain.ConfirmationAutomatic, domain.ScenarioRequiresAction)
	if _, err := svc.Confirm(context.Background(), intent.ID, method.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Cancel(intent.ID); err != nil {
		t.Fatal(err)
	}
	events, err := repository.ListOutboxEvents(10)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"payment_intent.created", "payment_intent.requires_action", "payment_intent.canceled"}
	if len(events) != len(want) {
		t.Fatalf("got %d events, want %d", len(events), len(want))
	}
	for i := range want {
		if events[i].Type != want[i] {
			t.Errorf("event %d = %q, want %q", i, events[i].Type, want[i])
		}
	}
}

type barrierPaymentRepository struct {
	store.Repository
	targetID string
	arrived  int32
	release  chan struct{}
}

func (r *barrierPaymentRepository) GetPaymentIntent(id string) (domain.PaymentIntent, error) {
	intent, err := r.Repository.GetPaymentIntent(id)
	if err != nil || id != r.targetID {
		return intent, err
	}
	count := atomic.AddInt32(&r.arrived, 1)
	if count == 2 {
		close(r.release)
	}
	if count <= 2 {
		<-r.release
	}
	return intent, nil
}

func TestConcurrentConfirmAcrossServiceInstancesUsesOptimisticVersion(t *testing.T) {
	repo := store.NewMemoryRepository()
	processorAdapter := processor.NewSimulatedProcessor()
	creator := NewPaymentService(repo, processorAdapter)
	intent, method := createIntentAndMethod(t, creator, domain.CaptureAutomatic, domain.ConfirmationAutomatic, domain.ScenarioSuccess)

	shared := &barrierPaymentRepository{
		Repository: repo,
		targetID:   intent.ID,
		release:    make(chan struct{}),
	}
	serviceA := NewPaymentService(shared, processorAdapter)
	serviceB := NewPaymentService(shared, processorAdapter)

	type result struct {
		intent domain.PaymentIntent
		err    error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for _, svc := range []*PaymentService{serviceA, serviceB} {
		go func(svc *PaymentService) {
			<-start
			created, err := svc.Confirm(context.Background(), intent.ID, method.ID)
			results <- result{intent: created, err: err}
		}(svc)
	}
	close(start)

	successes := 0
	conflicts := 0
	for i := 0; i < 2; i++ {
		got := <-results
		if got.err == nil {
			successes++
			if got.intent.Status != domain.StatusSucceeded {
				t.Fatalf("successful confirmation status=%s, want succeeded", got.intent.Status)
			}
		} else {
			conflicts++
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("successes=%d conflicts=%d, want exactly one of each", successes, conflicts)
	}
	attempts, err := creator.ListAttempts(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 1 {
		t.Fatalf("attempt count=%d, want 1", len(attempts))
	}
	stored, err := creator.GetPaymentIntent(intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != domain.StatusSucceeded || stored.Version < 3 {
		t.Fatalf("unexpected final PaymentIntent: status=%s version=%d", stored.Status, stored.Version)
	}
}
