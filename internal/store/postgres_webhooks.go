package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/example/payrail/internal/domain"
)

func (r *PostgresRepository) CreateWebhookEndpoint(endpoint domain.WebhookEndpoint) error {
	eventTypes, err := json.Marshal(endpoint.EventTypes)
	if err != nil {
		return err
	}
	_, err = r.db.Exec(`INSERT INTO webhook_endpoints
		(id, url, enabled, event_types, signing_secret, created_at, updated_at)
		VALUES ($1,$2,$3,$4::jsonb,$5,$6,$7)`, endpoint.ID, endpoint.URL,
		endpoint.Enabled, string(eventTypes), endpoint.SigningSecret,
		endpoint.CreatedAt, endpoint.UpdatedAt)
	return mapSQLError(err)
}

func scanWebhookEndpoint(row rowScanner) (domain.WebhookEndpoint, error) {
	var endpoint domain.WebhookEndpoint
	var eventTypes []byte
	err := row.Scan(&endpoint.ID, &endpoint.URL, &endpoint.Enabled,
		&eventTypes, &endpoint.SigningSecret, &endpoint.CreatedAt, &endpoint.UpdatedAt)
	if err != nil {
		return domain.WebhookEndpoint{}, err
	}
	if err := json.Unmarshal(eventTypes, &endpoint.EventTypes); err != nil {
		return domain.WebhookEndpoint{}, err
	}
	return endpoint, nil
}

const webhookEndpointColumns = `id, url, enabled, event_types, signing_secret, created_at, updated_at`

func (r *PostgresRepository) GetWebhookEndpoint(id string) (domain.WebhookEndpoint, error) {
	endpoint, err := scanWebhookEndpoint(r.db.QueryRow(`SELECT `+webhookEndpointColumns+` FROM webhook_endpoints WHERE id=$1`, id))
	return endpoint, mapSQLError(err)
}

func (r *PostgresRepository) ListWebhookEndpoints(eventType string) ([]domain.WebhookEndpoint, error) {
	rows, err := r.db.Query(`SELECT `+webhookEndpointColumns+` FROM webhook_endpoints
		WHERE enabled=TRUE AND (event_types @> jsonb_build_array('*') OR event_types @> jsonb_build_array($1::text))
		ORDER BY created_at, id`, eventType)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]domain.WebhookEndpoint, 0)
	for rows.Next() {
		endpoint, err := scanWebhookEndpoint(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, endpoint)
	}
	return result, rows.Err()
}

func (r *PostgresRepository) ListAllWebhookEndpoints() ([]domain.WebhookEndpoint, error) {
	rows, err := r.db.Query(`SELECT ` + webhookEndpointColumns + ` FROM webhook_endpoints ORDER BY created_at DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]domain.WebhookEndpoint, 0)
	for rows.Next() {
		endpoint, err := scanWebhookEndpoint(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, endpoint)
	}
	return result, rows.Err()
}

func (r *PostgresRepository) SetWebhookEndpointEnabled(id string, enabled bool, updatedAt time.Time) error {
	result, err := r.db.Exec(`UPDATE webhook_endpoints SET enabled=$2, updated_at=$3 WHERE id=$1`, id, enabled, updatedAt)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PostgresRepository) FanOutOutboxEvent(eventID, workerID string, endpointIDs []string, publishedAt time.Time) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var eventType string
	err = tx.QueryRow(`SELECT event_type FROM outbox_events
		WHERE id=$1 AND status='processing' AND locked_by=$2 AND locked_until>$3
		FOR UPDATE`, eventID, workerID, publishedAt).Scan(&eventType)
	if err != nil {
		return mapSQLError(err)
	}
	for _, endpointID := range endpointIDs {
		var eventTypes []byte
		var enabled bool
		err := tx.QueryRow(`SELECT enabled, event_types FROM webhook_endpoints WHERE id=$1 FOR SHARE`, endpointID).Scan(&enabled, &eventTypes)
		if err != nil {
			return mapSQLError(err)
		}
		var subscriptions []string
		if err := json.Unmarshal(eventTypes, &subscriptions); err != nil {
			return err
		}
		if !enabled || !subscribesTo(subscriptions, eventType) {
			return ErrConflict
		}
		deliveryID := stableDeliveryID(eventID, endpointID)
		_, err = tx.Exec(`INSERT INTO webhook_deliveries
			(id, event_id, endpoint_id, event_type, status, available_at, created_at)
			VALUES ($1,$2,$3,$4,'pending',$5,$5)
			ON CONFLICT (event_id, endpoint_id) DO NOTHING`, deliveryID, eventID, endpointID, eventType, publishedAt)
		if err != nil {
			return mapSQLError(err)
		}
	}
	result, err := tx.Exec(`UPDATE outbox_events SET status='dispatched', published_at=$3,
		locked_by=NULL, locked_until=NULL, last_error=NULL
		WHERE id=$1 AND status='processing' AND locked_by=$2 AND locked_until>$3`, eventID, workerID, publishedAt)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrConflict
	}
	return tx.Commit()
}

func (r *PostgresRepository) ClaimWebhookDeliveries(workerID string, limit int, lease time.Duration, now time.Time) ([]domain.WebhookDeliveryJob, error) {
	if workerID == "" || limit <= 0 || lease <= 0 {
		return nil, ErrConflict
	}
	tx, err := r.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT
		d.id, d.event_id, d.endpoint_id, d.event_type, d.status, d.attempts, d.replay_count,
		d.available_at, COALESCE(d.locked_by,''), COALESCE(d.locked_until,'epoch'::timestamptz),
		COALESCE(d.last_http_status,0), COALESCE(d.last_error,''), d.created_at, d.delivered_at,
		e.id, e.url, e.enabled, e.event_types, e.signing_secret, e.created_at, e.updated_at,
		o.payload
		FROM webhook_deliveries d
		JOIN webhook_endpoints e ON e.id=d.endpoint_id
		JOIN outbox_events o ON o.id=d.event_id
		WHERE (d.status='pending' AND d.available_at <= $1)
		   OR (d.status='processing' AND d.locked_until <= $1)
		ORDER BY d.available_at, d.created_at, d.id
		LIMIT $2 FOR UPDATE OF d SKIP LOCKED`, now, limit)
	if err != nil {
		return nil, err
	}
	jobs := make([]domain.WebhookDeliveryJob, 0, limit)
	for rows.Next() {
		var job domain.WebhookDeliveryJob
		var status string
		var deliveredAt sql.NullTime
		var eventTypes, payload []byte
		var endpointEnabled bool
		if err := rows.Scan(
			&job.Delivery.ID, &job.Delivery.EventID, &job.Delivery.EndpointID, &job.Delivery.EventType,
			&status, &job.Delivery.Attempts, &job.Delivery.ReplayCount, &job.Delivery.AvailableAt,
			&job.Delivery.LockedBy, &job.Delivery.LockedUntil, &job.Delivery.LastHTTPStatus,
			&job.Delivery.LastError, &job.Delivery.CreatedAt, &deliveredAt,
			&job.Endpoint.ID, &job.Endpoint.URL, &endpointEnabled, &eventTypes,
			&job.Endpoint.SigningSecret, &job.Endpoint.CreatedAt, &job.Endpoint.UpdatedAt,
			&payload,
		); err != nil {
			_ = rows.Close()
			return nil, err
		}
		job.Delivery.Status = status
		if deliveredAt.Valid {
			job.Delivery.DeliveredAt = &deliveredAt.Time
		}
		job.Endpoint.Enabled = endpointEnabled
		if err := json.Unmarshal(eventTypes, &job.Endpoint.EventTypes); err != nil {
			_ = rows.Close()
			return nil, err
		}
		job.Payload = append([]byte(nil), payload...)
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	for i := range jobs {
		job := &jobs[i]
		job.Delivery.Status = domain.WebhookDeliveryProcessing
		job.Delivery.Attempts++
		job.Delivery.LockedBy = workerID
		job.Delivery.LockedUntil = now.Add(lease)
		_, err := tx.Exec(`UPDATE webhook_deliveries SET status='processing', attempts=$2,
			locked_by=$3, locked_until=$4 WHERE id=$1`, job.Delivery.ID,
			job.Delivery.Attempts, workerID, job.Delivery.LockedUntil)
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return jobs, nil
}

func scanWebhookDelivery(row rowScanner) (domain.WebhookDelivery, error) {
	var delivery domain.WebhookDelivery
	var status string
	var deliveredAt sql.NullTime
	err := row.Scan(&delivery.ID, &delivery.EventID, &delivery.EndpointID, &delivery.EventType,
		&status, &delivery.Attempts, &delivery.ReplayCount, &delivery.AvailableAt,
		&delivery.LockedBy, &delivery.LockedUntil, &delivery.LastHTTPStatus,
		&delivery.LastError, &delivery.CreatedAt, &deliveredAt)
	if err != nil {
		return domain.WebhookDelivery{}, err
	}
	delivery.Status = status
	if deliveredAt.Valid {
		delivery.DeliveredAt = &deliveredAt.Time
	}
	return delivery, nil
}

const webhookDeliveryColumns = `id, event_id, endpoint_id, event_type, status, attempts, replay_count,
	available_at, COALESCE(locked_by,''), COALESCE(locked_until,'epoch'::timestamptz),
	COALESCE(last_http_status,0), COALESCE(last_error,''), created_at, delivered_at`

func (r *PostgresRepository) CompleteWebhookDelivery(deliveryID, workerID string, httpStatus int, responseBody string, duration time.Duration, now time.Time) error {
	return r.finishWebhookDelivery(deliveryID, workerID, httpStatus, responseBody, "", duration, time.Time{}, now, 0, true)
}

func (r *PostgresRepository) RetryWebhookDelivery(deliveryID, workerID string, httpStatus int, responseBody, lastError string, duration time.Duration, availableAt, now time.Time, maxAttempts int) error {
	return r.finishWebhookDelivery(deliveryID, workerID, httpStatus, responseBody, lastError, duration, availableAt, now, maxAttempts, false)
}

func (r *PostgresRepository) finishWebhookDelivery(deliveryID, workerID string, httpStatus int, responseBody, attemptError string, duration time.Duration, availableAt, now time.Time, maxAttempts int, success bool) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	delivery, err := scanWebhookDelivery(tx.QueryRow(`SELECT `+webhookDeliveryColumns+` FROM webhook_deliveries
		WHERE id=$1 AND status='processing' AND locked_by=$2 AND locked_until>$3 FOR UPDATE`, deliveryID, workerID, now))
	if err != nil {
		return mapSQLError(err)
	}
	attemptID := stableAttemptID(delivery.ID, delivery.ReplayCount, delivery.Attempts)
	_, err = tx.Exec(`INSERT INTO webhook_delivery_attempts
		(id, delivery_id, replay_count, attempt_number, http_status, response_body, error, duration_ms, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, attemptID, delivery.ID, delivery.ReplayCount,
		delivery.Attempts, nullableInt(httpStatus), nullableString(responseBody), nullableString(attemptError),
		duration.Milliseconds(), now)
	if err != nil {
		return mapSQLError(err)
	}
	status := domain.WebhookDeliveryPending
	if success {
		status = domain.WebhookDeliveryDelivered
	} else if maxAttempts > 0 && delivery.Attempts >= maxAttempts {
		status = domain.WebhookDeliveryDeadLetter
	}
	var deliveredAt any
	if success {
		deliveredAt = now
	}
	var nextAvailable any
	if status == domain.WebhookDeliveryPending {
		nextAvailable = availableAt
	}
	_, err = tx.Exec(`UPDATE webhook_deliveries SET status=$2, available_at=COALESCE($3,available_at),
		locked_by=NULL, locked_until=NULL, last_http_status=$4, last_error=$5, delivered_at=$6
		WHERE id=$1`, delivery.ID, status, nextAvailable, nullableInt(httpStatus), nullableString(attemptError), deliveredAt)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func nullableInt(value int) any {
	if value <= 0 {
		return nil
	}
	return value
}

func (r *PostgresRepository) GetWebhookDelivery(id string) (domain.WebhookDelivery, error) {
	delivery, err := scanWebhookDelivery(r.db.QueryRow(`SELECT `+webhookDeliveryColumns+` FROM webhook_deliveries WHERE id=$1`, id))
	return delivery, mapSQLError(err)
}

func (r *PostgresRepository) ListWebhookDeliveries(endpointID string, limit int) ([]domain.WebhookDelivery, error) {
	if _, err := r.GetWebhookEndpoint(endpointID); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := r.db.Query(`SELECT `+webhookDeliveryColumns+` FROM webhook_deliveries WHERE endpoint_id=$1 ORDER BY created_at DESC, id DESC LIMIT $2`, endpointID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]domain.WebhookDelivery, 0)
	for rows.Next() {
		delivery, err := scanWebhookDelivery(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, delivery)
	}
	return result, rows.Err()
}

func (r *PostgresRepository) ListWebhookDeliveryAttempts(deliveryID string) ([]domain.WebhookDeliveryAttempt, error) {
	if _, err := r.GetWebhookDelivery(deliveryID); err != nil {
		return nil, err
	}
	rows, err := r.db.Query(`SELECT id, delivery_id, replay_count, attempt_number,
		COALESCE(http_status,0), COALESCE(response_body,''), COALESCE(error,''), duration_ms, created_at
		FROM webhook_delivery_attempts WHERE delivery_id=$1 ORDER BY created_at, id`, deliveryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]domain.WebhookDeliveryAttempt, 0)
	for rows.Next() {
		var attempt domain.WebhookDeliveryAttempt
		if err := rows.Scan(&attempt.ID, &attempt.DeliveryID, &attempt.ReplayCount,
			&attempt.AttemptNumber, &attempt.HTTPStatus, &attempt.ResponseBody,
			&attempt.Error, &attempt.DurationMS, &attempt.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, attempt)
	}
	return result, rows.Err()
}

func (r *PostgresRepository) ReplayWebhookDelivery(id string, now time.Time) error {
	result, err := r.db.Exec(`UPDATE webhook_deliveries SET status='pending', attempts=0,
		replay_count=replay_count+1, available_at=$2, locked_by=NULL, locked_until=NULL,
		last_http_status=NULL, last_error=NULL, delivered_at=NULL
		WHERE id=$1 AND status='dead_letter'`, id, now)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		var exists bool
		if err := r.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM webhook_deliveries WHERE id=$1)`, id).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		return fmt.Errorf("only dead-letter deliveries can be replayed: %w", ErrConflict)
	}
	return nil
}
