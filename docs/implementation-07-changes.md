# Implementation 07: Multi-instance concurrency and load testing

This milestone completes the next portion of Week 3. It addresses stale PaymentIntent writes across multiple service instances, adds deterministic concurrency tests, and provides a repeatable HTTP load-test client.

## 1. PaymentIntent optimistic-concurrency token

**Files:** `internal/domain/payment.go`, `internal/store/migrations/006_payment_intent_versions.sql`

`PaymentIntent` now has an internal revision field:

```go
Version int64 `json:"-"`
```

The `json:"-"` tag keeps this implementation detail out of the public API. New PaymentIntents start at revision 1. Migration 006 adds a non-null `BIGINT` column with a default of 1 and a positive-value constraint.

The revision is a compare-and-swap token: a caller can update the object only if the stored revision still matches the revision it read.

## 2. PostgreSQL compare-and-swap update

**File:** `internal/store/postgres.go`

The repository update now has this essential shape:

```sql
UPDATE payment_intents
SET ..., version = version + 1
WHERE id = $1 AND version = $23;
```

The final parameter is the expected revision. PostgreSQL updates the row and increments its revision in one atomic statement. If `RowsAffected()` is zero, the object was stale (or no longer exists), so the repository returns `ErrConflict`.

`paymentIntentColumns`, `scanPaymentIntent`, and `paymentIntentArgs` were updated to read and write the revision. Both PaymentIntent creation paths persist revision 1.

## 3. In-memory repository mirrors the rule

**Files:** `internal/store/memory.go`, `internal/store/memory_financials.go`

The in-memory repository checks the expected revision while holding its existing repository mutex. It rejects stale updates and stores the next revision when a write succeeds. Capture/accounting writes use the same check. Refund reservation/completion updates also advance the PaymentIntent version.

This keeps tests and local in-memory mode behaviour aligned with PostgreSQL compare-and-swap semantics. The mutex is still necessary inside the in-memory repository because maps are not concurrency-safe; it is not the cross-process correctness mechanism.

## 4. Service-layer revision handling and removal of the global payment mutex

**File:** `internal/service/payments.go`

The former `PaymentService`-wide mutex was removed. That mutex serialized all mutations within one process but could not coordinate another PayRail process, so it was not sufficient for multi-instance correctness and unnecessarily serialized unrelated payments.

The service now passes the revision it read to the repository. After a successful repository write, it increments the revision on its local object before using it for the next transition:

```go
expectedVersion := normalizedPaymentVersion(intent.Version)
if err := s.repo.SavePaymentState(intent, attempt, event); err != nil {
    return domain.PaymentIntent{}, MapStoreError(err, "payment intent")
}
intent.Version = expectedVersion + 1
return intent.Clone(), nil
```

That local increment matters when one request performs multiple persisted transitions, such as automatic confirmation followed by capture. Each subsequent write must use the revision produced by the previous successful write.

The same logic was added to `saveCapturedPaymentState`. Automatic authentication completion, authorization pre-operation persistence, and capture pre-operation persistence now use the returned updated object so they carry the current revision forward.

## 5. Deterministic cross-instance concurrency tests

**Files:**

- `internal/store/outbox_test.go`
- `internal/service/payments_test.go`
- `internal/service/reconciliation_test.go`
- `internal/service/financials_test.go`

The tests use separate service instances sharing one repository. A small test repository wrapper synchronizes the first two reads so both services receive the same revision before either mutation proceeds. This creates the race deterministically instead of hoping the scheduler happens to produce it.

The tests cover:

- two concurrent confirmations: one commits and the stale writer conflicts; only one PaymentAttempt is created;
- two concurrent reconciliations: one finalization wins; only one capture and capture journal exist;
- two concurrent partial refunds: the completed plus pending refund amount never exceeds the captured amount;
- direct repository stale-version updates: the first update increments the revision and the stale update is rejected.

## 6. Optional PostgreSQL concurrency integration test

**File:** `internal/store/postgres_concurrency_integration_test.go`

This build-tagged test opens two independent `PostgresRepository` instances against the same database. It verifies that one repository can update a PaymentIntent while the second repository's stale update receives `ErrConflict`. It also deliberately causes an outbox insert to fail inside a payment-state transaction and verifies that the preceding PaymentIntent change rolls back.

Run it against a dedicated disposable database after the optional pgx module is available:

```bash
PAYRAIL_TEST_DATABASE_URL='postgres://...' go test -tags postgres ./internal/store
```

The test must not be pointed at a database containing data you need: it runs migrations and creates/cleans test records.

## 7. HTTP load-test client

**Files:** `cmd/loadtest/main.go`, `cmd/loadtest/main_test.go`, `Makefile`

The new command behaves like an external merchant client. It creates one simulated successful card PaymentMethod per worker, then repeatedly creates and confirms PaymentIntents over HTTP. It records end-to-end create-plus-confirm latency, successful payments, failed operations, and total measured API requests.

The command supports duration, concurrency, amount, currency, request timeout, base URL, and optional JSON output. Its report includes payments/second, HTTP requests/second, P50/P95/P99 latency, minimum/maximum latency, Go version, and CPU count.

Each invocation generates a cryptographically random run ID and incorporates it into customer IDs and idempotency keys. This prevents a repeated benchmark run against the same in-memory app from receiving a cached response from an earlier run.

Example:

```bash
go run ./cmd/loadtest \
  -base-url http://127.0.0.1:8080 \
  -duration 30s \
  -concurrency 10 \
  -amount 49900 \
  -currency INR \
  -json benchmark-results.json
```

The Makefile has a `loadtest` target with environment-variable overrides. The command's percentile calculation and configuration bounds have unit tests.

## 8. Benchmark documentation

**Files:** `docs/benchmarking.md`, `docs/benchmark-results.md`

The benchmark guide explains how to run and compare tests. The results document records a five-second in-memory concurrency sweep at 1, 5, 10, 25, and 50 workers. Throughput increased but tail latency also rose. These are local simulator measurements, not production capacity claims.

## 9. Important remaining limitations

- The simulator's processor-operation cache is process-local. It does not survive a simulator restart, unlike a real PSP's durable idempotency and lookup service.
- Reconciliation candidate scans are bounded but do not yet use a dedicated distributed lease. Multiple instances can perform redundant lookups or safe re-submissions; processor idempotency and PaymentIntent compare-and-swap prevent duplicate local finalization when the external provider honours its contract.
- The API idempotency record and the business operation/response cache are not one atomic transaction. A process crash after business commit but before cached-response completion can leave an `in_progress` record.
- PostgreSQL integration tests require a reachable PostgreSQL database and the optional pgx driver; they were not run in the development environment used to prepare this milestone.
- Load results use in-memory storage and a local simulator. They do not represent Stripe, banks, or production infrastructure.
