package domain

import "time"

// OutboxEvent is an event that must be fanned out after the database transaction
// that changed its aggregate commits. Payload is the complete serialized event.
type OutboxEvent struct {
	ID          string     `json:"id"`
	Type        string     `json:"type"`
	AggregateID string     `json:"aggregate_id"`
	Payload     []byte     `json:"payload"`
	Status      string     `json:"status"`
	Attempts    int        `json:"attempts"`
	AvailableAt time.Time  `json:"available_at"`
	LockedBy    string     `json:"-"`
	LockedUntil time.Time  `json:"-"`
	CreatedAt   time.Time  `json:"created_at"`
	PublishedAt *time.Time `json:"published_at,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
}

const (
	OutboxPending    = "pending"
	OutboxProcessing = "processing"
	OutboxDispatched = "dispatched"
	OutboxDelivered  = "delivered" // retained for compatibility with the earlier repository API
)

func (e OutboxEvent) Clone() OutboxEvent {
	e.Payload = append([]byte(nil), e.Payload...)
	if e.PublishedAt != nil {
		publishedAt := *e.PublishedAt
		e.PublishedAt = &publishedAt
	}
	return e
}
