package store

import (
	"errors"
	"sync"

	"github.com/example/payrail/internal/domain"
)

var ErrNotFound = errors.New("resource not found")
var ErrConflict = errors.New("resource already exists")

type Repository interface {
	CreatePaymentIntent(domain.PaymentIntent) error
	GetPaymentIntent(id string) (domain.PaymentIntent, error)
	SavePaymentIntent(domain.PaymentIntent) error
	CreatePaymentMethod(domain.PaymentMethod) error
	GetPaymentMethod(id string) (domain.PaymentMethod, error)
	AddAttempt(domain.PaymentAttempt) error
	SaveAttempt(domain.PaymentAttempt) error
	ListAttempts(paymentIntentID string) ([]domain.PaymentAttempt, error)
}

// MemoryRepository is intentionally process-local. It is useful for learning
// domain behaviour, but it is not durable and is not suitable for real money.
type MemoryRepository struct {
	mu               sync.RWMutex
	intents          map[string]domain.PaymentIntent
	methods          map[string]domain.PaymentMethod
	attempts         map[string]domain.PaymentAttempt
	attemptsByIntent map[string][]string
	idempotency      map[string]idempotencyRecord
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
		intents:          make(map[string]domain.PaymentIntent),
		methods:          make(map[string]domain.PaymentMethod),
		attempts:         make(map[string]domain.PaymentAttempt),
		attemptsByIntent: make(map[string][]string),
		idempotency:      make(map[string]idempotencyRecord),
	}
}

func (r *MemoryRepository) CreatePaymentIntent(p domain.PaymentIntent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.intents[p.ID]; exists {
		return ErrConflict
	}
	r.intents[p.ID] = p.Clone()
	return nil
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
	if _, exists := r.intents[p.ID]; !exists {
		return ErrNotFound
	}
	r.intents[p.ID] = p.Clone()
	return nil
}

func (r *MemoryRepository) CreatePaymentMethod(p domain.PaymentMethod) error {
	r.mu.Lock()
	defer r.mu.Unlock()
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
