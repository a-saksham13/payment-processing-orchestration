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

var _ OutboxRepository = (*MemoryRepository)(nil)
var _ OutboxRepository = (*PostgresRepository)(nil)

func validateOutboxEvent(event domain.OutboxEvent, aggregateID string) error {
	if event.ID == "" || event.Type == "" || event.AggregateID != aggregateID || !json.Valid(event.Payload) {
		return ErrConflict
	}
	return nil
}
