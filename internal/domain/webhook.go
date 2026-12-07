package domain

import "time"

// WebhookEndpoint is a merchant-configured destination for event notifications.
// SigningSecret is intentionally excluded from JSON responses; it is returned
// only once when the endpoint is created.
type WebhookEndpoint struct {
	ID            string    `json:"id"`
	URL           string    `json:"url"`
	Enabled       bool      `json:"enabled"`
	EventTypes    []string  `json:"event_types"`
	SigningSecret string    `json:"-"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func (e WebhookEndpoint) Clone() WebhookEndpoint {
	e.EventTypes = append([]string(nil), e.EventTypes...)
	return e
}

const (
	WebhookDeliveryPending    = "pending"
	WebhookDeliveryProcessing = "processing"
	WebhookDeliveryDelivered  = "delivered"
	WebhookDeliveryDeadLetter = "dead_letter"
)

// WebhookDelivery represents one event sent to one destination. The same
// outbox event can therefore produce several independent delivery records.
type WebhookDelivery struct {
	ID             string     `json:"id"`
	EventID        string     `json:"event_id"`
	EndpointID     string     `json:"endpoint_id"`
	EventType      string     `json:"event_type"`
	Status         string     `json:"status"`
	Attempts       int        `json:"attempts"`
	ReplayCount    int        `json:"replay_count"`
	AvailableAt    time.Time  `json:"available_at"`
	LockedBy       string     `json:"-"`
	LockedUntil    time.Time  `json:"-"`
	LastHTTPStatus int        `json:"last_http_status,omitempty"`
	LastError      string     `json:"last_error,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	DeliveredAt    *time.Time `json:"delivered_at,omitempty"`
}

func (d WebhookDelivery) Clone() WebhookDelivery {
	if d.DeliveredAt != nil {
		value := *d.DeliveredAt
		d.DeliveredAt = &value
	}
	return d
}

// WebhookDeliveryJob is the private work package claimed by a worker. It
// combines the delivery record with its destination credentials and payload.
type WebhookDeliveryJob struct {
	Delivery WebhookDelivery
	Endpoint WebhookEndpoint
	Payload  []byte
}

func (j WebhookDeliveryJob) Clone() WebhookDeliveryJob {
	j.Delivery = j.Delivery.Clone()
	j.Endpoint = j.Endpoint.Clone()
	j.Payload = append([]byte(nil), j.Payload...)
	return j
}

// WebhookDeliveryAttempt is an immutable audit record for one HTTP attempt.
type WebhookDeliveryAttempt struct {
	ID            string    `json:"id"`
	DeliveryID    string    `json:"delivery_id"`
	ReplayCount   int       `json:"replay_count"`
	AttemptNumber int       `json:"attempt_number"`
	HTTPStatus    int       `json:"http_status,omitempty"`
	ResponseBody  string    `json:"response_body,omitempty"`
	Error         string    `json:"error,omitempty"`
	DurationMS    int64     `json:"duration_ms"`
	CreatedAt     time.Time `json:"created_at"`
}
