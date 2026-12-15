package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/example/payrail/internal/domain"
	"github.com/example/payrail/internal/service"
	"github.com/example/payrail/internal/store"
)

type PaymentApplication interface {
	CreatePaymentMethod(customerID string, methodType domain.PaymentMethodType, scenario domain.TestScenario) (domain.PaymentMethod, error)
	GetPaymentMethod(id string) (domain.PaymentMethod, error)
	CreatePaymentIntent(amount int64, currency, customerID string, captureMethod domain.CaptureMethod, confirmationMethod domain.ConfirmationMethod) (domain.PaymentIntent, error)
	GetPaymentIntent(id string) (domain.PaymentIntent, error)
	Confirm(ctx context.Context, intentID, paymentMethodID string) (domain.PaymentIntent, error)
	CompleteAction(ctx context.Context, intentID string) (domain.PaymentIntent, error)
	Capture(ctx context.Context, intentID string, amountToCapture int64) (domain.PaymentIntent, error)
	Cancel(intentID string) (domain.PaymentIntent, error)
	ListAttempts(intentID string) ([]domain.PaymentAttempt, error)
}

type WebhookApplication interface {
	CreateEndpoint(rawURL string, eventTypes []string) (domain.WebhookEndpoint, error)
	GetEndpoint(id string) (domain.WebhookEndpoint, error)
	ListEndpoints() ([]domain.WebhookEndpoint, error)
	SetEndpointEnabled(id string, enabled bool) error
	GetDelivery(id string) (domain.WebhookDelivery, error)
	ListDeliveries(endpointID string, limit int) ([]domain.WebhookDelivery, error)
	ListDeliveryAttempts(deliveryID string) ([]domain.WebhookDeliveryAttempt, error)
	ReplayDelivery(id string) error
}

type FinancialApplication interface {
	CreateRefund(ctx context.Context, paymentIntentID string, amount int64, reason string) (domain.Refund, error)
	GetCapture(paymentIntentID string) (domain.Capture, error)
	GetRefund(id string) (domain.Refund, error)
	ListRefunds(paymentIntentID string, limit int) ([]domain.Refund, error)
	GetBalance(merchantID, currency string) (domain.Balance, error)
	ListLedgerEntries(merchantID, currency string, limit int) ([]domain.LedgerJournalEntry, error)
	CreateSettlementBatch(merchantID, currency string) (domain.SettlementBatch, error)
	GetSettlementBatch(id string) (domain.SettlementBatch, error)
	CreatePayout(merchantID, currency string, amount int64, destination string) (domain.Payout, error)
	GetPayout(id string) (domain.Payout, error)
	MarkPayoutPaid(id string) (domain.Payout, error)
}

type Handler struct {
	app         PaymentApplication
	webhooks    WebhookApplication
	financial   FinancialApplication
	idempotency store.IdempotencyRepository
	logger      *slog.Logger
}

func NewHandler(app PaymentApplication, webhooks WebhookApplication, idempotency store.IdempotencyRepository, logger *slog.Logger, financial ...FinancialApplication) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	h := &Handler{app: app, webhooks: webhooks, idempotency: idempotency, logger: logger}
	if len(financial) > 0 {
		h.financial = financial[0]
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", h.health)
	mux.HandleFunc("POST /v1/payment_methods", h.createPaymentMethod)
	mux.HandleFunc("GET /v1/payment_methods/{id}", h.getPaymentMethod)
	mux.HandleFunc("POST /v1/payment_intents", h.createPaymentIntent)
	mux.HandleFunc("GET /v1/payment_intents/{id}", h.getPaymentIntent)
	mux.HandleFunc("GET /v1/payment_intents/{id}/attempts", h.listAttempts)
	mux.HandleFunc("POST /v1/payment_intents/{id}/confirm", h.confirm)
	mux.HandleFunc("POST /v1/payment_intents/{id}/complete_action", h.completeAction)
	mux.HandleFunc("POST /v1/payment_intents/{id}/capture", h.capture)
	mux.HandleFunc("POST /v1/payment_intents/{id}/cancel", h.cancel)
	mux.HandleFunc("POST /v1/webhook_endpoints", h.createWebhookEndpoint)
	mux.HandleFunc("GET /v1/webhook_endpoints", h.listWebhookEndpoints)
	mux.HandleFunc("GET /v1/webhook_endpoints/{id}", h.getWebhookEndpoint)
	mux.HandleFunc("POST /v1/webhook_endpoints/{id}/enable", h.enableWebhookEndpoint)
	mux.HandleFunc("POST /v1/webhook_endpoints/{id}/disable", h.disableWebhookEndpoint)
	mux.HandleFunc("GET /v1/webhook_endpoints/{id}/deliveries", h.listWebhookDeliveries)
	mux.HandleFunc("GET /v1/webhook_deliveries/{id}", h.getWebhookDelivery)
	mux.HandleFunc("GET /v1/webhook_deliveries/{id}/attempts", h.listWebhookDeliveryAttempts)
	mux.HandleFunc("POST /v1/webhook_deliveries/{id}/replay", h.replayWebhookDelivery)
	if h.financial != nil {
		mux.HandleFunc("POST /v1/refunds", h.createRefund)
		mux.HandleFunc("GET /v1/payment_intents/{id}/capture", h.getCapture)
		mux.HandleFunc("GET /v1/refunds/{id}", h.getRefund)
		mux.HandleFunc("GET /v1/payment_intents/{id}/refunds", h.listRefunds)
		mux.HandleFunc("GET /v1/balance", h.getBalance)
		mux.HandleFunc("GET /v1/ledger/journals", h.listLedgerEntries)
		mux.HandleFunc("POST /v1/settlement_batches", h.createSettlementBatch)
		mux.HandleFunc("GET /v1/settlement_batches/{id}", h.getSettlementBatch)
		mux.HandleFunc("POST /v1/payouts", h.createPayout)
		mux.HandleFunc("GET /v1/payouts/{id}", h.getPayout)
		mux.HandleFunc("POST /v1/payouts/{id}/mark_paid", h.markPayoutPaid)
	}
	return h.withMiddleware(idempotencyMiddleware{store: h.idempotency}.wrap(mux))
}

func (h *Handler) withMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method == http.MethodPost && !strings.HasPrefix(r.URL.Path, "/healthz") {
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "service": "payrail"})
}

type createPaymentMethodRequest struct {
	CustomerID   string                   `json:"customer_id"`
	Type         domain.PaymentMethodType `json:"type"`
	TestScenario domain.TestScenario      `json:"test_scenario"`
}

func (h *Handler) createPaymentMethod(w http.ResponseWriter, r *http.Request) {
	var req createPaymentMethodRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	method, err := h.app.CreatePaymentMethod(req.CustomerID, req.Type, req.TestScenario)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, method)
}

func (h *Handler) getPaymentMethod(w http.ResponseWriter, r *http.Request) {
	method, err := h.app.GetPaymentMethod(r.PathValue("id"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, method)
}

type createPaymentIntentRequest struct {
	Amount             int64                     `json:"amount"`
	Currency           string                    `json:"currency"`
	CustomerID         string                    `json:"customer_id"`
	CaptureMethod      domain.CaptureMethod      `json:"capture_method"`
	ConfirmationMethod domain.ConfirmationMethod `json:"confirmation_method"`
}

func (h *Handler) createPaymentIntent(w http.ResponseWriter, r *http.Request) {
	var req createPaymentIntentRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	intent, err := h.app.CreatePaymentIntent(req.Amount, req.Currency, req.CustomerID, req.CaptureMethod, req.ConfirmationMethod)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, intent)
}

func (h *Handler) getPaymentIntent(w http.ResponseWriter, r *http.Request) {
	intent, err := h.app.GetPaymentIntent(r.PathValue("id"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, intent)
}

func (h *Handler) listAttempts(w http.ResponseWriter, r *http.Request) {
	attempts, err := h.app.ListAttempts(r.PathValue("id"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": attempts})
}

type confirmRequest struct {
	PaymentMethodID string `json:"payment_method_id"`
}

func (h *Handler) confirm(w http.ResponseWriter, r *http.Request) {
	var req confirmRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if strings.TrimSpace(req.PaymentMethodID) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "payment_method_id is required")
		return
	}
	intent, err := h.app.Confirm(r.Context(), r.PathValue("id"), req.PaymentMethodID)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, intent)
}

func (h *Handler) completeAction(w http.ResponseWriter, r *http.Request) {
	if err := decodeEmptyOrJSON(w, r); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	intent, err := h.app.CompleteAction(r.Context(), r.PathValue("id"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, intent)
}

type captureRequest struct {
	AmountToCapture int64 `json:"amount_to_capture"`
}

func (h *Handler) capture(w http.ResponseWriter, r *http.Request) {
	var req captureRequest
	if err := decodeEmptyOrJSONInto(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	intent, err := h.app.Capture(r.Context(), r.PathValue("id"), req.AmountToCapture)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, intent)
}

func (h *Handler) cancel(w http.ResponseWriter, r *http.Request) {
	if err := decodeEmptyOrJSON(w, r); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	intent, err := h.app.Cancel(r.PathValue("id"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, intent)
}

type createWebhookEndpointRequest struct {
	URL        string   `json:"url"`
	EventTypes []string `json:"event_types"`
}

func (h *Handler) createWebhookEndpoint(w http.ResponseWriter, r *http.Request) {
	var req createWebhookEndpointRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	endpoint, err := h.webhooks.CreateEndpoint(req.URL, req.EventTypes)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	// The signing secret is returned only at creation. Subsequent endpoint
	// retrievals intentionally omit it.
	writeJSON(w, http.StatusCreated, map[string]any{
		"data":           endpoint,
		"signing_secret": endpoint.SigningSecret,
	})
}

func (h *Handler) listWebhookEndpoints(w http.ResponseWriter, _ *http.Request) {
	endpoints, err := h.webhooks.ListEndpoints()
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": endpoints})
}

func (h *Handler) getWebhookEndpoint(w http.ResponseWriter, r *http.Request) {
	endpoint, err := h.webhooks.GetEndpoint(r.PathValue("id"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": endpoint})
}

func (h *Handler) enableWebhookEndpoint(w http.ResponseWriter, r *http.Request) {
	h.setWebhookEndpointEnabled(w, r, true)
}

func (h *Handler) disableWebhookEndpoint(w http.ResponseWriter, r *http.Request) {
	h.setWebhookEndpointEnabled(w, r, false)
}

func (h *Handler) setWebhookEndpointEnabled(w http.ResponseWriter, r *http.Request, enabled bool) {
	if err := decodeEmptyOrJSON(w, r); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if err := h.webhooks.SetEndpointEnabled(r.PathValue("id"), enabled); err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": r.PathValue("id"), "enabled": enabled})
}

func (h *Handler) listWebhookDeliveries(w http.ResponseWriter, r *http.Request) {
	deliveries, err := h.webhooks.ListDeliveries(r.PathValue("id"), 100)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": deliveries})
}

func (h *Handler) getWebhookDelivery(w http.ResponseWriter, r *http.Request) {
	delivery, err := h.webhooks.GetDelivery(r.PathValue("id"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": delivery})
}

func (h *Handler) listWebhookDeliveryAttempts(w http.ResponseWriter, r *http.Request) {
	attempts, err := h.webhooks.ListDeliveryAttempts(r.PathValue("id"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": attempts})
}

func (h *Handler) replayWebhookDelivery(w http.ResponseWriter, r *http.Request) {
	if err := decodeEmptyOrJSON(w, r); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	id := r.PathValue("id")
	if err := h.webhooks.ReplayDelivery(id); err != nil {
		h.writeServiceError(w, err)
		return
	}
	delivery, err := h.webhooks.GetDelivery(id)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"data": delivery})
}

type createRefundRequest struct {
	PaymentIntentID string `json:"payment_intent_id"`
	Amount          int64  `json:"amount"`
	Reason          string `json:"reason"`
}

func (h *Handler) createRefund(w http.ResponseWriter, r *http.Request) {
	var req createRefundRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if strings.TrimSpace(req.PaymentIntentID) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "payment_intent_id is required")
		return
	}
	refund, err := h.financial.CreateRefund(r.Context(), req.PaymentIntentID, req.Amount, req.Reason)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	status := http.StatusCreated
	if refund.Status == domain.RefundPending {
		status = http.StatusAccepted
	}
	writeJSON(w, status, refund)
}

func (h *Handler) getCapture(w http.ResponseWriter, r *http.Request) {
	capture, err := h.financial.GetCapture(r.PathValue("id"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, capture)
}

func (h *Handler) getRefund(w http.ResponseWriter, r *http.Request) {
	refund, err := h.financial.GetRefund(r.PathValue("id"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, refund)
}

func (h *Handler) listRefunds(w http.ResponseWriter, r *http.Request) {
	refunds, err := h.financial.ListRefunds(r.PathValue("id"), 100)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": refunds})
}

func (h *Handler) getBalance(w http.ResponseWriter, r *http.Request) {
	balance, err := h.financial.GetBalance(r.URL.Query().Get("merchant_id"), r.URL.Query().Get("currency"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, balance)
}

func (h *Handler) listLedgerEntries(w http.ResponseWriter, r *http.Request) {
	entries, err := h.financial.ListLedgerEntries(r.URL.Query().Get("merchant_id"), r.URL.Query().Get("currency"), 100)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": entries})
}

type createSettlementBatchRequest struct {
	MerchantID string `json:"merchant_id"`
	Currency   string `json:"currency"`
}

func (h *Handler) createSettlementBatch(w http.ResponseWriter, r *http.Request) {
	var req createSettlementBatchRequest
	if err := decodeEmptyOrJSONInto(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	batch, err := h.financial.CreateSettlementBatch(req.MerchantID, req.Currency)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, batch)
}

func (h *Handler) getSettlementBatch(w http.ResponseWriter, r *http.Request) {
	batch, err := h.financial.GetSettlementBatch(r.PathValue("id"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, batch)
}

type createPayoutRequest struct {
	MerchantID  string `json:"merchant_id"`
	Currency    string `json:"currency"`
	Amount      int64  `json:"amount"`
	Destination string `json:"destination"`
}

func (h *Handler) createPayout(w http.ResponseWriter, r *http.Request) {
	var req createPayoutRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	payout, err := h.financial.CreatePayout(req.MerchantID, req.Currency, req.Amount, req.Destination)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, payout)
}

func (h *Handler) getPayout(w http.ResponseWriter, r *http.Request) {
	payout, err := h.financial.GetPayout(r.PathValue("id"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, payout)
}

func (h *Handler) markPayoutPaid(w http.ResponseWriter, r *http.Request) {
	if err := decodeEmptyOrJSON(w, r); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	payout, err := h.financial.MarkPayoutPaid(r.PathValue("id"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, payout)
}

func (h *Handler) writeServiceError(w http.ResponseWriter, err error) {
	var serviceErr *service.Error
	if errors.As(err, &serviceErr) {
		if serviceErr.InternalCause != nil {
			h.logger.Error("payment operation persistence failed", "error", serviceErr.InternalCause)
		}
		writeError(w, serviceErr.HTTPStatus, serviceErr.Code, serviceErr.Message)
		return
	}
	h.logger.Error("unhandled request error", "error", err)
	writeError(w, http.StatusInternalServerError, "internal_error", "an unexpected error occurred")
}

func decodeJSON(w http.ResponseWriter, r *http.Request, destination any) error {
	defer r.Body.Close()
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("request body must contain exactly one JSON value")
		}
		return err
	}
	return nil
}

func decodeEmptyOrJSON(w http.ResponseWriter, r *http.Request) error {
	return decodeEmptyOrJSONInto(w, r, &struct{}{})
}

func decodeEmptyOrJSONInto(w http.ResponseWriter, r *http.Request, destination any) error {
	if r.ContentLength == 0 {
		return nil
	}
	return decodeJSON(w, r, destination)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": message,
		},
	})
}
