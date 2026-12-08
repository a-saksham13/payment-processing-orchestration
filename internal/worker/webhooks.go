package worker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/example/payrail/internal/domain"
	"github.com/example/payrail/internal/observability"
	"github.com/example/payrail/internal/store"
	"github.com/example/payrail/internal/webhook"
)

const maxStoredResponseBody = 4096

type Config struct {
	WorkerID       string
	PollInterval   time.Duration
	BatchSize      int
	Concurrency    int
	LeaseDuration  time.Duration
	RequestTimeout time.Duration
	BaseRetryDelay time.Duration
	MaxRetryDelay  time.Duration
	MaxAttempts    int
	Metrics        *observability.Metrics
}

func DefaultConfig(workerID string) Config {
	return Config{
		WorkerID: workerID, PollInterval: 500 * time.Millisecond,
		BatchSize: 20, Concurrency: 10, LeaseDuration: 30 * time.Second,
		RequestTimeout: 8 * time.Second, BaseRetryDelay: 1 * time.Second,
		MaxRetryDelay: 5 * time.Minute, MaxAttempts: 8,
	}
}

type WebhookRunner struct {
	outbox   store.OutboxRepository
	webhooks store.WebhookRepository
	config   Config
	client   *http.Client
	logger   *slog.Logger
	now      func() time.Time
}

func NewWebhookRunner(outbox store.OutboxRepository, webhooks store.WebhookRepository, config Config, logger *slog.Logger) (*WebhookRunner, error) {
	if strings.TrimSpace(config.WorkerID) == "" || config.PollInterval <= 0 || config.BatchSize <= 0 || config.Concurrency <= 0 ||
		config.RequestTimeout <= 0 || config.LeaseDuration <= config.RequestTimeout || config.MaxAttempts <= 0 {
		return nil, fmt.Errorf("invalid webhook worker configuration: worker ID and positive limits are required, and lease duration must exceed request timeout")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &WebhookRunner{
		outbox: outbox, webhooks: webhooks, config: config, logger: logger, now: time.Now,
		client: &http.Client{
			Timeout: config.RequestTimeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				// Do not forward signed webhook requests or secrets to a redirect target.
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// Run starts two independent loops: one fans out durable outbox events into
// per-endpoint deliveries; the other performs the HTTP deliveries. Both loops
// stop when ctx is canceled.
func (r *WebhookRunner) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		r.runLoop(ctx, r.config.WorkerID+"-fanout", r.ProcessOutboxOnce)
	}()
	go func() {
		defer wg.Done()
		r.runLoop(ctx, r.config.WorkerID+"-delivery", r.ProcessDeliveriesOnce)
	}()
	wg.Wait()
}

func (r *WebhookRunner) runLoop(ctx context.Context, workerID string, process func(context.Context, string) (int, error)) {
	ticker := time.NewTicker(r.config.PollInterval)
	defer ticker.Stop()
	for {
		if _, err := process(ctx, workerID); err != nil && ctx.Err() == nil {
			r.logger.Error("webhook worker batch failed", "worker_id", workerID, "error", err)
			if r.config.Metrics != nil {
				kind := "delivery"
				if strings.HasSuffix(workerID, "-fanout") {
					kind = "fanout"
				}
				r.config.Metrics.RecordWorkerError(kind)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// ProcessOutboxOnce claims outbox rows and atomically creates one delivery for
// each subscribed endpoint. It is exported to make worker behaviour testable.
func (r *WebhookRunner) ProcessOutboxOnce(ctx context.Context, workerID string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	now := r.now().UTC()
	events, err := r.outbox.ClaimOutboxEvents(workerID, r.config.BatchSize, r.config.LeaseDuration, now)
	if err != nil {
		return 0, err
	}
	processed := 0
	var firstErr error
	for _, event := range events {
		if err := ctx.Err(); err != nil {
			return processed, err
		}
		endpoints, listErr := r.webhooks.ListWebhookEndpoints(event.Type)
		if listErr != nil {
			if retryErr := r.retryOutbox(event, workerID, listErr, now); retryErr != nil && firstErr == nil {
				firstErr = retryErr
			}
			continue
		}
		endpointIDs := make([]string, 0, len(endpoints))
		for _, endpoint := range endpoints {
			endpointIDs = append(endpointIDs, endpoint.ID)
		}
		if err := r.webhooks.FanOutOutboxEvent(event.ID, workerID, endpointIDs, now); err != nil {
			if retryErr := r.retryOutbox(event, workerID, err, now); retryErr != nil && firstErr == nil {
				firstErr = retryErr
			}
			continue
		}
		processed++
	}
	return processed, firstErr
}

func (r *WebhookRunner) retryOutbox(event domain.OutboxEvent, workerID string, cause error, now time.Time) error {
	delay := Backoff(event.Attempts, r.config.BaseRetryDelay, r.config.MaxRetryDelay)
	if err := r.outbox.RetryOutboxEvent(event.ID, workerID, cause.Error(), now.Add(delay), now); err != nil {
		return fmt.Errorf("retry outbox event %s after %v: %w", event.ID, cause, err)
	}
	r.logger.Warn("outbox event fan-out will be retried", "event_id", event.ID, "attempt", event.Attempts, "error", cause, "retry_in", delay)
	return nil
}

// ProcessDeliveriesOnce claims delivery rows and sends them concurrently up
// to the configured limit. The database lease is still the cross-instance
// coordination mechanism; this semaphore only limits local concurrency.
func (r *WebhookRunner) ProcessDeliveriesOnce(ctx context.Context, workerID string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	now := r.now().UTC()
	claimLimit := r.config.BatchSize
	if claimLimit > r.config.Concurrency {
		// Do not lease more work than this process can start immediately. This
		// avoids queued jobs expiring while they wait behind a local semaphore.
		claimLimit = r.config.Concurrency
	}
	jobs, err := r.webhooks.ClaimWebhookDeliveries(workerID, claimLimit, r.config.LeaseDuration, now)
	if err != nil {
		return 0, err
	}
	semaphore := make(chan struct{}, r.config.Concurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	processed := 0
	var firstErr error
	for _, job := range jobs {
		job := job
		select {
		case <-ctx.Done():
			wg.Wait()
			return processed, ctx.Err()
		case semaphore <- struct{}{}:
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-semaphore }()
			if err := r.deliverOne(ctx, workerID, job); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				return
			}
			mu.Lock()
			processed++
			mu.Unlock()
		}()
	}
	wg.Wait()
	return processed, firstErr
}

func (r *WebhookRunner) deliverOne(ctx context.Context, workerID string, job domain.WebhookDeliveryJob) error {
	started := time.Now()
	resultLabel := "transport_error"
	defer func() {
		if r.config.Metrics != nil {
			r.config.Metrics.RecordWebhookAttempt(resultLabel, time.Since(started))
		}
	}()
	timestamp := r.now().UTC()
	requestCtx, cancel := context.WithTimeout(ctx, r.config.RequestTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, job.Endpoint.URL, bytes.NewReader(job.Payload))
	if err != nil {
		return r.scheduleDeliveryRetry(workerID, job, 0, "", err.Error(), time.Since(started), timestamp)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "PayRail-Webhooks/1.0")
	request.Header.Set("PayRail-Event-Id", job.Delivery.EventID)
	request.Header.Set("PayRail-Delivery-Id", job.Delivery.ID)
	request.Header.Set(webhook.SignatureHeader, webhook.Sign(job.Endpoint.SigningSecret, timestamp, job.Payload))

	response, requestErr := r.client.Do(request)
	if requestErr != nil {
		// Transport errors can include the full URL. Avoid persisting query
		// parameters from a configured destination in diagnostic records.
		safeError := strings.ReplaceAll(requestErr.Error(), job.Endpoint.URL, "<webhook-endpoint>")
		return r.scheduleDeliveryRetry(workerID, job, 0, "", safeError, time.Since(started), timestamp)
	}
	defer response.Body.Close()
	responseBytes, readErr := io.ReadAll(io.LimitReader(response.Body, maxStoredResponseBody))
	if readErr != nil {
		resultLabel = "response_read_error"
		return r.scheduleDeliveryRetry(workerID, job, response.StatusCode, string(responseBytes), readErr.Error(), time.Since(started), timestamp)
	}
	responseBody := strings.TrimSpace(string(responseBytes))
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		if err := r.webhooks.CompleteWebhookDelivery(job.Delivery.ID, workerID, response.StatusCode, responseBody, time.Since(started), r.now().UTC()); err != nil {
			resultLabel = "acknowledgement_error"
			return fmt.Errorf("acknowledge webhook delivery %s: %w", job.Delivery.ID, err)
		}
		resultLabel = "success"
		r.logger.Info("webhook delivered", "delivery_id", job.Delivery.ID, "event_id", job.Delivery.EventID, "endpoint_id", job.Endpoint.ID, "http_status", response.StatusCode, "attempt", job.Delivery.Attempts)
		return nil
	}
	resultLabel = "http_error"
	return r.scheduleDeliveryRetry(workerID, job, response.StatusCode, responseBody,
		fmt.Sprintf("destination returned HTTP %d", response.StatusCode), time.Since(started), timestamp)
}

func (r *WebhookRunner) scheduleDeliveryRetry(workerID string, job domain.WebhookDeliveryJob, httpStatus int, responseBody, lastError string, duration time.Duration, now time.Time) error {
	delay := Backoff(job.Delivery.Attempts, r.config.BaseRetryDelay, r.config.MaxRetryDelay)
	availableAt := now.Add(delay)
	if err := r.webhooks.RetryWebhookDelivery(job.Delivery.ID, workerID, httpStatus,
		responseBody, lastError, duration, availableAt, now, r.config.MaxAttempts); err != nil {
		return fmt.Errorf("schedule retry for webhook delivery %s: %w", job.Delivery.ID, err)
	}
	deadLetter := job.Delivery.Attempts >= r.config.MaxAttempts
	if r.config.Metrics != nil {
		r.config.Metrics.RecordWebhookRetry(deadLetter)
	}
	if deadLetter {
		r.logger.Error("webhook delivery moved to dead-letter queue", "delivery_id", job.Delivery.ID, "event_id", job.Delivery.EventID, "attempts", job.Delivery.Attempts, "error", lastError)
	} else {
		r.logger.Warn("webhook delivery will be retried", "delivery_id", job.Delivery.ID, "attempt", job.Delivery.Attempts, "retry_in", delay, "error", lastError)
	}
	return nil
}

// Backoff returns capped exponential backoff with 0.5x-1.5x jitter. Jitter
// prevents many failing destinations from being retried in lockstep.
func Backoff(attempt int, base, maximum time.Duration) time.Duration {
	if base <= 0 {
		base = time.Second
	}
	if maximum <= 0 {
		maximum = 5 * time.Minute
	}
	if attempt < 1 {
		attempt = 1
	}
	delay := base
	for i := 1; i < attempt && delay < maximum; i++ {
		if delay > maximum/2 {
			delay = maximum
			break
		}
		delay *= 2
	}
	if delay > maximum {
		delay = maximum
	}
	jittered := time.Duration(float64(delay) * (0.5 + rand.Float64()))
	if jittered > maximum {
		return maximum
	}
	return jittered
}

func ParsePositiveDuration(value string, fallback time.Duration) time.Duration {
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func ParsePositiveInt(value string, fallback int) int {
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}
