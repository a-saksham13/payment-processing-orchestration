package store

// IdempotencyDecision describes what the HTTP layer should do after it tries
// to reserve an idempotency key.
type IdempotencyDecision string

const (
	IdempotencyReserved    IdempotencyDecision = "reserved"
	IdempotencyReplay      IdempotencyDecision = "replay"
	IdempotencyInProgress  IdempotencyDecision = "in_progress"
	IdempotencyKeyConflict IdempotencyDecision = "key_conflict"
)

// IdempotencyResult contains the stored response when a request is replayed.
type IdempotencyResult struct {
	Decision    IdempotencyDecision
	StatusCode  int
	ContentType string
	Body        []byte
}

// IdempotencyRepository stores request fingerprints and the first response.
// A database-backed implementation can later provide the same contract with
// a unique constraint and transactions.
type IdempotencyRepository interface {
	BeginIdempotency(scope, key, requestHash string) (IdempotencyResult, error)
	CompleteIdempotency(scope, key string, statusCode int, contentType string, body []byte) error
	AbandonIdempotency(scope, key string) error
}
