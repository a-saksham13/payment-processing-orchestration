package store

import (
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/example/payrail/internal/domain"
)

var ErrNotFound = errors.New("resource not found")
var ErrConflict = errors.New("resource already exists")

type Repository interface {
	OutboxRepository
	WebhookRepository
	FinancialRepository
	CreatePaymentIntent(domain.PaymentIntent) error
	CreatePaymentIntentWithEvent(domain.PaymentIntent, domain.OutboxEvent) error
	GetPaymentIntent(id string) (domain.PaymentIntent, error)
	SavePaymentIntent(domain.PaymentIntent) error
	SavePaymentState(domain.PaymentIntent, *domain.PaymentAttempt, *domain.OutboxEvent) error
	CreatePaymentMethod(domain.PaymentMethod) error
	GetPaymentMethod(id string) (domain.PaymentMethod, error)
	AddAttempt(domain.PaymentAttempt) error
	SaveAttempt(domain.PaymentAttempt) error
	ListAttempts(paymentIntentID string) ([]domain.PaymentAttempt, error)
	ListOutboxEvents(limit int) ([]domain.OutboxEvent, error)
	ListProcessingPaymentIntents(limit int) ([]domain.PaymentIntent, error)
	ClaimProcessingPaymentIntents(workerID string, limit int, lease time.Duration, now time.Time) ([]domain.PaymentIntent, error)
	ReleaseProcessingPaymentIntentClaim(paymentIntentID, workerID string) error
	DeferProcessingPaymentIntentReconciliation(paymentIntentID, workerID string, now time.Time) error
}

// MemoryRepository is intentionally process-local. It is useful for learning
// domain behaviour, but it is not durable and is not suitable for real money.
type reconciliationClaim struct {
	workerID    string
	lockedUntil time.Time
}

type MemoryRepository struct {
	mu                     sync.RWMutex
	intents                map[string]domain.PaymentIntent
	methods                map[string]domain.PaymentMethod
	attempts               map[string]domain.PaymentAttempt
	attemptsByIntent       map[string][]string
	idempotency            map[string]idempotencyRecord
	outboxEvents           map[string]domain.OutboxEvent
	outboxOrder            []string
	webhookEndpoints       map[string]domain.WebhookEndpoint
	webhookDeliveries      map[string]domain.WebhookDelivery
	webhookDeliveryOrder   []string
	webhookAttempts        map[string][]domain.WebhookDeliveryAttempt
	captures               map[string]domain.Capture
	capturesByIntent       map[string]string
	refunds                map[string]domain.Refund
	refundsByIntent        map[string][]string
	ledgerJournals         map[string]domain.LedgerJournalEntry
	ledgerJournalOrder     []string
	settlementBatches      map[string]domain.SettlementBatch
	reconciliationClaims   map[string]reconciliationClaim
	reconciliationFailures map[string]int
	payouts                map[string]domain.Payout
}

type idempotencyRecord struct {
	requestHash string
	inProgress  bool
	statusCode  int
	contentType string
	body        []byte
}

func NewMemoryRepository() *MemoryRepository {
	return &MemoryRepository{
		intents:                make(map[string]domain.PaymentIntent),
		methods:                make(map[string]domain.PaymentMethod),
		attempts:               make(map[string]domain.PaymentAttempt),
		attemptsByIntent:       make(map[string][]string),
		idempotency:            make(map[string]idempotencyRecord),
		outboxEvents:           make(map[string]domain.OutboxEvent),
		webhookEndpoints:       make(map[string]domain.WebhookEndpoint),
		webhookDeliveries:      make(map[string]domain.WebhookDelivery),
		webhookAttempts:        make(map[string][]domain.WebhookDeliveryAttempt),
		captures:               make(map[string]domain.Capture),
		capturesByIntent:       make(map[string]string),
		refunds:                make(map[string]domain.Refund),
		refundsByIntent:        make(map[string][]string),
		ledgerJournals:         make(map[string]domain.LedgerJournalEntry),
		settlementBatches:      make(map[string]domain.SettlementBatch),
		reconciliationClaims:   make(map[string]reconciliationClaim),
		reconciliationFailures: make(map[string]int),
		payouts:                make(map[string]domain.Payout),
	}
}

func (r *MemoryRepository) CreatePaymentIntent(p domain.PaymentIntent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.intents[p.ID]; exists {
		return ErrConflict
	}
	if p.Version < 1 {
		p.Version = 1
	}
	r.intents[p.ID] = p.Clone()
	return nil
}

func (r *MemoryRepository) CreatePaymentIntentWithEvent(p domain.PaymentIntent, event domain.OutboxEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.intents[p.ID]; exists {
		return ErrConflict
	}
	if p.Version < 1 {
		p.Version = 1
	}
	if err := validateOutboxEvent(event, p.ID); err != nil {
		return err
	}
	if _, exists := r.outboxEvents[event.ID]; exists {
		return ErrConflict
	}
	r.intents[p.ID] = p.Clone()
	r.addOutboxEventLocked(event)
	return nil
}

// SavePaymentState atomically updates the PaymentIntent, its optional attempt,
// and its optional outbox event under one repository lock.
func (r *MemoryRepository) SavePaymentState(p domain.PaymentIntent, attempt *domain.PaymentAttempt, event *domain.OutboxEvent) error {
	if p.PendingCaptureAmount < 0 || p.PendingCaptureAmount > p.Amount {
		return ErrConflict
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	current, exists := r.intents[p.ID]
	if !exists {
		return ErrNotFound
	}
	expectedVersion := p.Version
	if expectedVersion < 1 {
		expectedVersion = 1 // Compatibility for older in-memory fixtures.
	}
	if current.Version != expectedVersion {
		return ErrConflict
	}
	if attempt != nil {
		if attempt.PaymentIntentID != p.ID || attempt.ID == "" || attempt.AttemptNumber <= 0 {
			return ErrConflict
		}
		if _, exists := r.methods[attempt.PaymentMethodID]; !exists {
			return ErrNotFound
		}
		if existing, exists := r.attempts[attempt.ID]; exists && (existing.PaymentIntentID != p.ID || existing.PaymentMethodID != attempt.PaymentMethodID || existing.AttemptNumber != attempt.AttemptNumber) {
			return ErrConflict
		}
		for _, existingID := range r.attemptsByIntent[p.ID] {
			existing := r.attempts[existingID]
			if existing.ID != attempt.ID && existing.AttemptNumber == attempt.AttemptNumber {
				return ErrConflict
			}
		}
	}
	if event != nil {
		if err := validateOutboxEvent(*event, p.ID); err != nil {
			return err
		}
		if _, exists := r.outboxEvents[event.ID]; exists {
			return ErrConflict
		}
	}
	if attempt != nil {
		if _, exists := r.attempts[attempt.ID]; !exists {
			r.attemptsByIntent[p.ID] = append(r.attemptsByIntent[p.ID], attempt.ID)
		}
		r.attempts[attempt.ID] = *attempt
	}
	if current.Status != domain.StatusProcessing || p.Status != domain.StatusProcessing {
		delete(r.reconciliationFailures, p.ID)
	}
	p.Version = expectedVersion + 1
	r.intents[p.ID] = p.Clone()
	if event != nil {
		r.addOutboxEventLocked(*event)
	}
	return nil
}

func (r *MemoryRepository) addOutboxEventLocked(event domain.OutboxEvent) {
	if event.Status == "" {
		event.Status = domain.OutboxPending
	}
	if event.AvailableAt.IsZero() {
		event.AvailableAt = event.CreatedAt
	}
	if _, exists := r.outboxEvents[event.ID]; !exists {
		r.outboxOrder = append(r.outboxOrder, event.ID)
	}
	r.outboxEvents[event.ID] = event.Clone()
}

func (r *MemoryRepository) GetPaymentIntent(id string) (domain.PaymentIntent, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, exists := r.intents[id]
	if !exists {
		return domain.PaymentIntent{}, ErrNotFound
	}
	return p.Clone(), nil
}

func (r *MemoryRepository) SavePaymentIntent(p domain.PaymentIntent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	current, exists := r.intents[p.ID]
	if !exists {
		return ErrNotFound
	}
	expectedVersion := p.Version
	if expectedVersion < 1 {
		expectedVersion = 1
	}
	if current.Version != expectedVersion {
		return ErrConflict
	}
	p.Version = expectedVersion + 1
	r.intents[p.ID] = p.Clone()
	return nil
}

func (r *MemoryRepository) CreatePaymentMethod(p domain.PaymentMethod) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p.ID == "" || strings.TrimSpace(p.CustomerID) == "" {
		return ErrConflict
	}
	if _, exists := r.methods[p.ID]; exists {
		return ErrConflict
	}
	r.methods[p.ID] = p
	return nil
}

func (r *MemoryRepository) GetPaymentMethod(id string) (domain.PaymentMethod, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, exists := r.methods[id]
	if !exists {
		return domain.PaymentMethod{}, ErrNotFound
	}
	return p, nil
}

func (r *MemoryRepository) AddAttempt(a domain.PaymentAttempt) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.intents[a.PaymentIntentID]; !exists {
		return ErrNotFound
	}
	if _, exists := r.methods[a.PaymentMethodID]; !exists {
		return ErrNotFound
	}
	if _, exists := r.attempts[a.ID]; exists {
		return ErrConflict
	}
	r.attempts[a.ID] = a
	r.attemptsByIntent[a.PaymentIntentID] = append(r.attemptsByIntent[a.PaymentIntentID], a.ID)
	return nil
}

func (r *MemoryRepository) SaveAttempt(a domain.PaymentAttempt) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.attempts[a.ID]; !exists {
		return ErrNotFound
	}
	r.attempts[a.ID] = a
	return nil
}

func (r *MemoryRepository) ListAttempts(paymentIntentID string) ([]domain.PaymentAttempt, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, exists := r.intents[paymentIntentID]; !exists {
		return nil, ErrNotFound
	}
	ids := r.attemptsByIntent[paymentIntentID]
	result := make([]domain.PaymentAttempt, 0, len(ids))
	for _, id := range ids {
		result = append(result, r.attempts[id])
	}
	return result, nil
}

// ListProcessingPaymentIntents returns payments whose processor outcome is
// not yet final. The reconciler inspects their active attempts and asks the
// processor adapter for authoritative operation state.
func (r *MemoryRepository) ListProcessingPaymentIntents(limit int) ([]domain.PaymentIntent, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	result := make([]domain.PaymentIntent, 0)
	for _, intent := range r.intents {
		if intent.Status == domain.StatusProcessing {
			result = append(result, intent.Clone())
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].UpdatedAt.Equal(result[j].UpdatedAt) {
			return result[i].ID < result[j].ID
		}
		return result[i].UpdatedAt.Before(result[j].UpdatedAt)
	})
	if len(result) > limit {
		result = result[:limit]
	}
	return result, nil
}

// ClaimProcessingPaymentIntents atomically leases only due processing
// operations. The in-memory implementation mirrors PostgreSQL's claim
// semantics so service tests exercise the same ownership rules.
func (r *MemoryRepository) ClaimProcessingPaymentIntents(workerID string, limit int, lease time.Duration, now time.Time) ([]domain.PaymentIntent, error) {
	if strings.TrimSpace(workerID) == "" || lease <= 0 {
		return nil, ErrConflict
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	now = now.UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	candidates := make([]domain.PaymentIntent, 0)
	for _, intent := range r.intents {
		if intent.Status != domain.StatusProcessing {
			continue
		}
		if !intent.ReconcileAfter.IsZero() && intent.ReconcileAfter.After(now) {
			continue
		}
		claim, claimed := r.reconciliationClaims[intent.ID]
		if claimed && claim.lockedUntil.After(now) {
			continue
		}
		candidates = append(candidates, intent.Clone())
	}
	sort.Slice(candidates, func(i, j int) bool {
		left, right := candidates[i], candidates[j]
		if !left.ReconcileAfter.Equal(right.ReconcileAfter) {
			if left.ReconcileAfter.IsZero() {
				return true
			}
			if right.ReconcileAfter.IsZero() {
				return false
			}
			return left.ReconcileAfter.Before(right.ReconcileAfter)
		}
		if left.UpdatedAt.Equal(right.UpdatedAt) {
			return left.ID < right.ID
		}
		return left.UpdatedAt.Before(right.UpdatedAt)
	})
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	claimed := make([]domain.PaymentIntent, 0, len(candidates))
	for _, intent := range candidates {
		r.reconciliationClaims[intent.ID] = reconciliationClaim{workerID: workerID, lockedUntil: now.Add(lease)}
		claimed = append(claimed, intent)
	}
	return claimed, nil
}

// ReleaseProcessingPaymentIntentClaim releases a lease only when it is still
// owned by the caller. An expired/reclaimed lease is left untouched.
func (r *MemoryRepository) ReleaseProcessingPaymentIntentClaim(paymentIntentID, workerID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	claim, exists := r.reconciliationClaims[paymentIntentID]
	if exists && claim.workerID == workerID {
		delete(r.reconciliationClaims, paymentIntentID)
	}
	return nil
}

// DeferProcessingPaymentIntentReconciliation applies bounded exponential
// backoff after an unresolved or failed reconciliation attempt. It also
// releases the current claim so another worker cannot immediately repeat it.
func (r *MemoryRepository) DeferProcessingPaymentIntentReconciliation(paymentIntentID, workerID string, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	intent, exists := r.intents[paymentIntentID]
	if !exists {
		return ErrNotFound
	}
	claim, claimed := r.reconciliationClaims[paymentIntentID]
	if !claimed || claim.workerID != workerID {
		return ErrConflict
	}
	if intent.Status != domain.StatusProcessing {
		delete(r.reconciliationClaims, paymentIntentID)
		delete(r.reconciliationFailures, paymentIntentID)
		return nil
	}
	failures := r.reconciliationFailures[paymentIntentID]
	intent.ReconcileAfter = now.UTC().Add(reconciliationFailureBackoff(failures))
	r.reconciliationFailures[paymentIntentID] = failures + 1
	r.intents[paymentIntentID] = intent.Clone()
	delete(r.reconciliationClaims, paymentIntentID)
	return nil
}

func reconciliationFailureBackoff(failures int) time.Duration {
	delays := [...]time.Duration{
		5 * time.Second,
		10 * time.Second,
		20 * time.Second,
		40 * time.Second,
		80 * time.Second,
		160 * time.Second,
		5 * time.Minute,
	}
	if failures < 0 {
		failures = 0
	}
	if failures >= len(delays) {
		return delays[len(delays)-1]
	}
	return delays[failures]
}

func (r *MemoryRepository) ListOutboxEvents(limit int) ([]domain.OutboxEvent, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if limit <= 0 {
		limit = 100
	}
	if limit > len(r.outboxOrder) {
		limit = len(r.outboxOrder)
	}
	result := make([]domain.OutboxEvent, 0, limit)
	for _, id := range r.outboxOrder[:limit] {
		result = append(result, r.outboxEvents[id].Clone())
	}
	return result, nil
}

// ClaimOutboxEvents leases pending events to one worker. Expired leases can be
// claimed again, which makes delivery recoverable after a worker crash.
func (r *MemoryRepository) ClaimOutboxEvents(workerID string, limit int, lease time.Duration, now time.Time) ([]domain.OutboxEvent, error) {
	if workerID == "" || limit <= 0 || lease <= 0 {
		return nil, ErrConflict
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	claimed := make([]domain.OutboxEvent, 0, limit)
	for _, id := range r.outboxOrder {
		if len(claimed) >= limit {
			break
		}
		event := r.outboxEvents[id]
		eligible := (event.Status == domain.OutboxPending && !event.AvailableAt.After(now)) ||
			(event.Status == domain.OutboxProcessing && !event.LockedUntil.After(now))
		if !eligible {
			continue
		}
		event.Status = domain.OutboxProcessing
		event.Attempts++
		event.LockedBy = workerID
		event.LockedUntil = now.Add(lease)
		r.outboxEvents[id] = event
		claimed = append(claimed, event.Clone())
	}
	return claimed, nil
}

func (r *MemoryRepository) MarkOutboxEventDelivered(eventID, workerID string, publishedAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	event, ok := r.outboxEvents[eventID]
	if !ok {
		return ErrNotFound
	}
	if event.Status != domain.OutboxProcessing || event.LockedBy != workerID || !event.LockedUntil.After(publishedAt) {
		return ErrConflict
	}
	event.Status = domain.OutboxDelivered
	event.LockedBy = ""
	event.LockedUntil = time.Time{}
	event.PublishedAt = &publishedAt
	event.LastError = ""
	r.outboxEvents[eventID] = event
	return nil
}

func (r *MemoryRepository) RetryOutboxEvent(eventID, workerID, lastError string, availableAt, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	event, ok := r.outboxEvents[eventID]
	if !ok {
		return ErrNotFound
	}
	if event.Status != domain.OutboxProcessing || event.LockedBy != workerID || !event.LockedUntil.After(now) {
		return ErrConflict
	}
	event.Status = domain.OutboxPending
	event.LockedBy = ""
	event.LockedUntil = time.Time{}
	event.AvailableAt = availableAt
	event.LastError = lastError
	r.outboxEvents[eventID] = event
	return nil
}

func (r *MemoryRepository) BeginIdempotency(scope, key, requestHash string) (IdempotencyResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	storageKey := scope + "\x00" + key
	if existing, ok := r.idempotency[storageKey]; ok {
		if existing.requestHash != requestHash {
			return IdempotencyResult{Decision: IdempotencyKeyConflict}, nil
		}
		if existing.inProgress {
			return IdempotencyResult{Decision: IdempotencyInProgress}, nil
		}
		return IdempotencyResult{
			Decision:    IdempotencyReplay,
			StatusCode:  existing.statusCode,
			ContentType: existing.contentType,
			Body:        append([]byte(nil), existing.body...),
		}, nil
	}

	r.idempotency[storageKey] = idempotencyRecord{
		requestHash: requestHash,
		inProgress:  true,
	}
	return IdempotencyResult{Decision: IdempotencyReserved}, nil
}

func (r *MemoryRepository) CompleteIdempotency(scope, key string, statusCode int, contentType string, body []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	storageKey := scope + "\x00" + key
	record, ok := r.idempotency[storageKey]
	if !ok || !record.inProgress {
		return ErrNotFound
	}
	record.inProgress = false
	record.statusCode = statusCode
	record.contentType = contentType
	record.body = append([]byte(nil), body...)
	r.idempotency[storageKey] = record
	return nil
}

func (r *MemoryRepository) AbandonIdempotency(scope, key string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	storageKey := scope + "\x00" + key
	if record, ok := r.idempotency[storageKey]; ok && record.inProgress {
		delete(r.idempotency, storageKey)
	}
	return nil
}
