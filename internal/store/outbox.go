package store

import (
	"encoding/json"
	"time"

	"github.com/example/payrail/internal/domain"
)

// OutboxRepository is the queue-facing view of the transactional outbox.
// A worker claims an event lease, performs delivery, then marks it delivered
// or schedules a retry. Implementations must only allow the current lease
// owner to acknowledge or retry an event.
type OutboxRepository interface {
	ListOutboxEvents(limit int) ([]domain.OutboxEvent, error)
	ClaimOutboxEvents(workerID string, limit int, lease time.Duration, now time.Time) ([]domain.OutboxEvent, error)
	MarkOutboxEventDelivered(eventID, workerID string, publishedAt time.Time) error
	RetryOutboxEvent(eventID, workerID, lastError string, availableAt, now time.Time) error
}

// WebhookRepository owns endpoint configuration and per-destination delivery
// state. FanOutOutboxEvent must atomically create deliveries and acknowledge
// the claimed outbox event.
type WebhookRepository interface {
	CreateWebhookEndpoint(domain.WebhookEndpoint) error
	GetWebhookEndpoint(id string) (domain.WebhookEndpoint, error)
	ListWebhookEndpoints(eventType string) ([]domain.WebhookEndpoint, error)
	ListAllWebhookEndpoints() ([]domain.WebhookEndpoint, error)
	SetWebhookEndpointEnabled(id string, enabled bool, updatedAt time.Time) error
	FanOutOutboxEvent(eventID, workerID string, endpointIDs []string, publishedAt time.Time) error
	ClaimWebhookDeliveries(workerID string, limit int, lease time.Duration, now time.Time) ([]domain.WebhookDeliveryJob, error)
	CompleteWebhookDelivery(deliveryID, workerID string, httpStatus int, responseBody string, duration time.Duration, now time.Time) error
	RetryWebhookDelivery(deliveryID, workerID string, httpStatus int, responseBody, lastError string, duration time.Duration, availableAt, now time.Time, maxAttempts int) error
	GetWebhookDelivery(id string) (domain.WebhookDelivery, error)
	ListWebhookDeliveries(endpointID string, limit int) ([]domain.WebhookDelivery, error)
	ListWebhookDeliveryAttempts(deliveryID string) ([]domain.WebhookDeliveryAttempt, error)
	ReplayWebhookDelivery(id string, now time.Time) error
}

var _ OutboxRepository = (*MemoryRepository)(nil)
var _ OutboxRepository = (*PostgresRepository)(nil)

func validateOutboxEvent(event domain.OutboxEvent, aggregateID string) error {
	if event.ID == "" || event.Type == "" || event.AggregateID != aggregateID || !json.Valid(event.Payload) {
		return ErrConflict
	}
	return nil
}

var _ WebhookRepository = (*MemoryRepository)(nil)
var _ WebhookRepository = (*PostgresRepository)(nil)
