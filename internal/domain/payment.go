package domain

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

type PaymentIntentStatus string

const (
	StatusRequiresPaymentMethod PaymentIntentStatus = "requires_payment_method"
	StatusRequiresConfirmation  PaymentIntentStatus = "requires_confirmation"
	StatusRequiresAction        PaymentIntentStatus = "requires_action"
	StatusProcessing            PaymentIntentStatus = "processing"
	StatusRequiresCapture       PaymentIntentStatus = "requires_capture"
	StatusSucceeded             PaymentIntentStatus = "succeeded"
	StatusCanceled              PaymentIntentStatus = "canceled"
)

type CaptureMethod string

const (
	CaptureAutomatic CaptureMethod = "automatic"
	CaptureManual    CaptureMethod = "manual"
)

type ConfirmationMethod string

const (
	ConfirmationAutomatic ConfirmationMethod = "automatic"
	ConfirmationManual    ConfirmationMethod = "manual"
)

type PaymentMethodType string

const PaymentMethodCard PaymentMethodType = "card"

type TestScenario string

const (
	ScenarioSuccess        TestScenario = "success"
	ScenarioDecline        TestScenario = "decline"
	ScenarioRequiresAction TestScenario = "requires_action"
	ScenarioAmbiguous      TestScenario = "ambiguous"
)

type AttemptStatus string

const (
	AttemptPending        AttemptStatus = "pending"
	AttemptRequiresAction AttemptStatus = "requires_action"
	AttemptAuthenticated  AttemptStatus = "authenticated"
	AttemptAuthorized     AttemptStatus = "authorized"
	AttemptCaptured       AttemptStatus = "captured"
	AttemptDeclined       AttemptStatus = "declined"
	AttemptOutcomeUnknown AttemptStatus = "outcome_unknown"
)

type PaymentError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type NextAction struct {
	Type        string `json:"type"`
	Description string `json:"description"`
}

type PaymentIntent struct {
	// Version is an internal optimistic-concurrency token. It is deliberately
	// omitted from the public API representation.
	Version              int64               `json:"-"`
	ID                   string              `json:"id"`
	Object               string              `json:"object"`
	CustomerID           string              `json:"customer_id"`
	MerchantID           string              `json:"merchant_id"`
	PaymentMethodID      string              `json:"payment_method_id,omitempty"`
	Amount               int64               `json:"amount"`
	Currency             string              `json:"currency"`
	Status               PaymentIntentStatus `json:"status"`
	CaptureMethod        CaptureMethod       `json:"capture_method"`
	ConfirmationMethod   ConfirmationMethod  `json:"confirmation_method"`
	AmountCapturable     int64               `json:"amount_capturable"`
	PendingCaptureAmount int64               `json:"-"`
	AmountReceived       int64               `json:"amount_received"`
	AmountRefunded       int64               `json:"amount_refunded"`
	AmountRefundPending  int64               `json:"amount_refund_pending"`
	LastPaymentError     *PaymentError       `json:"last_payment_error,omitempty"`
	NextAction           *NextAction         `json:"next_action,omitempty"`
	AuthorizationID      string              `json:"authorization_id,omitempty"`
	CreatedAt            time.Time           `json:"created_at"`
	UpdatedAt            time.Time           `json:"updated_at"`
	ReconcileAfter       time.Time           `json:"-"`
	CanceledAt           *time.Time          `json:"canceled_at,omitempty"`
	AuthenticationDone   bool                `json:"-"`
	ActiveAttemptID      string              `json:"-"`
}

type PaymentMethod struct {
	ID           string            `json:"id"`
	Object       string            `json:"object"`
	Type         PaymentMethodType `json:"type"`
	CustomerID   string            `json:"customer_id"`
	TestScenario TestScenario      `json:"test_scenario"`
	Brand        string            `json:"brand"`
	Last4        string            `json:"last4"`
	CreatedAt    time.Time         `json:"created_at"`
}

type PaymentAttempt struct {
	ID                 string        `json:"id"`
	PaymentIntentID    string        `json:"payment_intent_id"`
	PaymentMethodID    string        `json:"payment_method_id"`
	AttemptNumber      int           `json:"attempt_number"`
	Status             AttemptStatus `json:"status"`
	ProcessorReference string        `json:"processor_reference,omitempty"`
	FailureCode        string        `json:"failure_code,omitempty"`
	FailureMessage     string        `json:"failure_message,omitempty"`
	CreatedAt          time.Time     `json:"created_at"`
	UpdatedAt          time.Time     `json:"updated_at"`
}

func (p PaymentIntent) Clone() PaymentIntent {
	if p.LastPaymentError != nil {
		copy := *p.LastPaymentError
		p.LastPaymentError = &copy
	}
	if p.NextAction != nil {
		copy := *p.NextAction
		p.NextAction = &copy
	}
	if p.CanceledAt != nil {
		copy := *p.CanceledAt
		p.CanceledAt = &copy
	}
	return p
}

func (p *PaymentIntent) ValidateNew() error {
	if p.Amount <= 0 {
		return errors.New("amount must be greater than zero")
	}
	currency := strings.ToUpper(strings.TrimSpace(p.Currency))
	if len(currency) != 3 {
		return errors.New("currency must be a three-letter code")
	}
	p.Currency = currency
	if strings.TrimSpace(p.CustomerID) == "" {
		return errors.New("customer_id is required")
	}
	if strings.TrimSpace(p.MerchantID) == "" {
		p.MerchantID = DemoMerchantID
	}
	if p.CaptureMethod == "" {
		p.CaptureMethod = CaptureAutomatic
	}
	if p.CaptureMethod != CaptureAutomatic && p.CaptureMethod != CaptureManual {
		return fmt.Errorf("unsupported capture_method %q", p.CaptureMethod)
	}
	if p.ConfirmationMethod == "" {
		p.ConfirmationMethod = ConfirmationAutomatic
	}
	if p.ConfirmationMethod != ConfirmationAutomatic && p.ConfirmationMethod != ConfirmationManual {
		return fmt.Errorf("unsupported confirmation_method %q", p.ConfirmationMethod)
	}
	return nil
}

func (p PaymentIntent) CanCancel() bool {
	switch p.Status {
	case StatusRequiresPaymentMethod, StatusRequiresConfirmation, StatusRequiresAction, StatusRequiresCapture:
		return true
	default:
		return false
	}
}
