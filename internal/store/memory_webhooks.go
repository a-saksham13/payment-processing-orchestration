package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"time"

	"github.com/example/payrail/internal/domain"
)

func (r *MemoryRepository) CreateWebhookEndpoint(endpoint domain.WebhookEndpoint) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if endpoint.ID == "" || endpoint.URL == "" || endpoint.SigningSecret == "" || len(endpoint.EventTypes) == 0 {
		return ErrConflict
	}
	if _, exists := r.webhookEndpoints[endpoint.ID]; exists {
		return ErrConflict
	}
	r.webhookEndpoints[endpoint.ID] = endpoint.Clone()
	return nil
}

func (r *MemoryRepository) GetWebhookEndpoint(id string) (domain.WebhookEndpoint, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	endpoint, ok := r.webhookEndpoints[id]
	if !ok {
		return domain.WebhookEndpoint{}, ErrNotFound
	}
	return endpoint.Clone(), nil
}

func (r *MemoryRepository) ListWebhookEndpoints(eventType string) ([]domain.WebhookEndpoint, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make([]domain.WebhookEndpoint, 0)
	for _, endpoint := range r.webhookEndpoints {
		if !endpoint.Enabled || !subscribesTo(endpoint.EventTypes, eventType) {
			continue
		}
		result = append(result, endpoint.Clone())
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result, nil
}

func (r *MemoryRepository) ListAllWebhookEndpoints() ([]domain.WebhookEndpoint, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make([]domain.WebhookEndpoint, 0, len(r.webhookEndpoints))
	for _, endpoint := range r.webhookEndpoints {
		result = append(result, endpoint.Clone())
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result, nil
}

func (r *MemoryRepository) SetWebhookEndpointEnabled(id string, enabled bool, updatedAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	endpoint, ok := r.webhookEndpoints[id]
	if !ok {
		return ErrNotFound
	}
	endpoint.Enabled = enabled
	endpoint.UpdatedAt = updatedAt
	r.webhookEndpoints[id] = endpoint
	return nil
}

func (r *MemoryRepository) FanOutOutboxEvent(eventID, workerID string, endpointIDs []string, publishedAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	event, ok := r.outboxEvents[eventID]
	if !ok {
		return ErrNotFound
	}
	if event.Status != domain.OutboxProcessing || event.LockedBy != workerID || !event.LockedUntil.After(publishedAt) {
		return ErrConflict
	}
	// Validate every destination before writing any delivery so this method is
	// atomic even in the in-memory repository.
	for _, endpointID := range endpointIDs {
		endpoint, exists := r.webhookEndpoints[endpointID]
		if !exists || !endpoint.Enabled || !subscribesTo(endpoint.EventTypes, event.Type) {
			return ErrConflict
		}
	}
	for _, endpointID := range endpointIDs {
		endpoint := r.webhookEndpoints[endpointID]
		deliveryID := stableDeliveryID(event.ID, endpoint.ID)
		if _, exists := r.webhookDeliveries[deliveryID]; exists {
			continue
		}
		delivery := domain.WebhookDelivery{
			ID: deliveryID, EventID: event.ID, EndpointID: endpoint.ID,
			EventType: event.Type, Status: domain.WebhookDeliveryPending,
			AvailableAt: publishedAt, CreatedAt: publishedAt,
		}
		r.webhookDeliveries[deliveryID] = delivery
		r.webhookDeliveryOrder = append(r.webhookDeliveryOrder, deliveryID)
	}
	event.Status = domain.OutboxDispatched
	event.LockedBy = ""
	event.LockedUntil = time.Time{}
	event.PublishedAt = timePointer(publishedAt)
	event.LastError = ""
	r.outboxEvents[eventID] = event
	return nil
}

func (r *MemoryRepository) ClaimWebhookDeliveries(workerID string, limit int, lease time.Duration, now time.Time) ([]domain.WebhookDeliveryJob, error) {
	if workerID == "" || limit <= 0 || lease <= 0 {
		return nil, ErrConflict
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	jobs := make([]domain.WebhookDeliveryJob, 0, limit)
	for _, id := range r.webhookDeliveryOrder {
		if len(jobs) >= limit {
			break
		}
		delivery := r.webhookDeliveries[id]
		eligible := (delivery.Status == domain.WebhookDeliveryPending && !delivery.AvailableAt.After(now)) ||
			(delivery.Status == domain.WebhookDeliveryProcessing && !delivery.LockedUntil.After(now))
		if !eligible {
			continue
		}
		endpoint, endpointOK := r.webhookEndpoints[delivery.EndpointID]
		event, eventOK := r.outboxEvents[delivery.EventID]
		if !endpointOK || !eventOK {
			continue
		}
		delivery.Status = domain.WebhookDeliveryProcessing
		delivery.Attempts++
		delivery.LockedBy = workerID
		delivery.LockedUntil = now.Add(lease)
		r.webhookDeliveries[id] = delivery
		jobs = append(jobs, domain.WebhookDeliveryJob{
			Delivery: delivery.Clone(), Endpoint: endpoint.Clone(),
			Payload: append([]byte(nil), event.Payload...),
		})
	}
	return jobs, nil
}

func (r *MemoryRepository) CompleteWebhookDelivery(deliveryID, workerID string, httpStatus int, responseBody string, duration time.Duration, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delivery, ok := r.webhookDeliveries[deliveryID]
	if !ok {
		return ErrNotFound
	}
	if delivery.Status != domain.WebhookDeliveryProcessing || delivery.LockedBy != workerID || !delivery.LockedUntil.After(now) {
		return ErrConflict
	}
	r.appendWebhookAttemptLocked(delivery, httpStatus, responseBody, "", duration, now)
	delivery.Status = domain.WebhookDeliveryDelivered
	delivery.LastHTTPStatus = httpStatus
	delivery.LastError = ""
	delivery.LockedBy = ""
	delivery.LockedUntil = time.Time{}
	delivery.DeliveredAt = timePointer(now)
	r.webhookDeliveries[deliveryID] = delivery
	return nil
}

func (r *MemoryRepository) RetryWebhookDelivery(deliveryID, workerID string, httpStatus int, responseBody, lastError string, duration time.Duration, availableAt, now time.Time, maxAttempts int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delivery, ok := r.webhookDeliveries[deliveryID]
	if !ok {
		return ErrNotFound
	}
	if delivery.Status != domain.WebhookDeliveryProcessing || delivery.LockedBy != workerID || !delivery.LockedUntil.After(now) {
		return ErrConflict
	}
	r.appendWebhookAttemptLocked(delivery, httpStatus, responseBody, lastError, duration, now)
	delivery.LastHTTPStatus = httpStatus
	delivery.LastError = lastError
	delivery.LockedBy = ""
	delivery.LockedUntil = time.Time{}
	if maxAttempts > 0 && delivery.Attempts >= maxAttempts {
		delivery.Status = domain.WebhookDeliveryDeadLetter
		delivery.AvailableAt = time.Time{}
	} else {
		delivery.Status = domain.WebhookDeliveryPending
		delivery.AvailableAt = availableAt
	}
	r.webhookDeliveries[deliveryID] = delivery
	return nil
}

func (r *MemoryRepository) appendWebhookAttemptLocked(delivery domain.WebhookDelivery, httpStatus int, responseBody, attemptError string, duration time.Duration, now time.Time) {
	id := stableAttemptID(delivery.ID, delivery.ReplayCount, delivery.Attempts)
	r.webhookAttempts[delivery.ID] = append(r.webhookAttempts[delivery.ID], domain.WebhookDeliveryAttempt{
		ID: id, DeliveryID: delivery.ID, ReplayCount: delivery.ReplayCount,
		AttemptNumber: delivery.Attempts, HTTPStatus: httpStatus,
		ResponseBody: responseBody, Error: attemptError,
		DurationMS: duration.Milliseconds(), CreatedAt: now,
	})
}

func (r *MemoryRepository) GetWebhookDelivery(id string) (domain.WebhookDelivery, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	delivery, ok := r.webhookDeliveries[id]
	if !ok {
		return domain.WebhookDelivery{}, ErrNotFound
	}
	return delivery.Clone(), nil
}

func (r *MemoryRepository) ListWebhookDeliveries(endpointID string, limit int) ([]domain.WebhookDelivery, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, ok := r.webhookEndpoints[endpointID]; !ok {
		return nil, ErrNotFound
	}
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	result := make([]domain.WebhookDelivery, 0)
	for i := len(r.webhookDeliveryOrder) - 1; i >= 0 && len(result) < limit; i-- {
		delivery := r.webhookDeliveries[r.webhookDeliveryOrder[i]]
		if delivery.EndpointID == endpointID {
			result = append(result, delivery.Clone())
		}
	}
	return result, nil
}

func (r *MemoryRepository) ListWebhookDeliveryAttempts(deliveryID string) ([]domain.WebhookDeliveryAttempt, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, ok := r.webhookDeliveries[deliveryID]; !ok {
		return nil, ErrNotFound
	}
	result := append([]domain.WebhookDeliveryAttempt(nil), r.webhookAttempts[deliveryID]...)
	return result, nil
}

func (r *MemoryRepository) ReplayWebhookDelivery(id string, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delivery, ok := r.webhookDeliveries[id]
	if !ok {
		return ErrNotFound
	}
	if delivery.Status != domain.WebhookDeliveryDeadLetter {
		return ErrConflict
	}
	delivery.Status = domain.WebhookDeliveryPending
	delivery.Attempts = 0
	delivery.ReplayCount++
	delivery.AvailableAt = now
	delivery.LockedBy = ""
	delivery.LockedUntil = time.Time{}
	delivery.LastHTTPStatus = 0
	delivery.LastError = ""
	delivery.DeliveredAt = nil
	r.webhookDeliveries[id] = delivery
	return nil
}

func subscribesTo(eventTypes []string, eventType string) bool {
	for _, candidate := range eventTypes {
		if candidate == "*" || candidate == eventType {
			return true
		}
	}
	return false
}

func stableDeliveryID(eventID, endpointID string) string {
	digest := sha256.Sum256([]byte(eventID + "\x00" + endpointID))
	return "whd_" + hex.EncodeToString(digest[:12])
}

func stableAttemptID(deliveryID string, replayCount, attemptNumber int) string {
	value := fmt.Sprintf("%s\x00%d\x00%d", deliveryID, replayCount, attemptNumber)
	digest := sha256.Sum256([]byte(value))
	return "wha_" + hex.EncodeToString(digest[:12])
}

func timePointer(value time.Time) *time.Time {
	copy := value
	return &copy
}
