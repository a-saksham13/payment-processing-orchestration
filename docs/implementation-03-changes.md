# Implementation 03: PostgreSQL and transactional outbox

## Goal

Complete the Week 1 persistence and event-recording foundation while retaining the in-memory implementation for fast unit tests.

## Changes

1. Added `domain.OutboxEvent`, which represents a serialized event plus its delivery metadata.
2. Extended the repository contract with `CreatePaymentIntentWithEvent` and `SavePaymentState`.
3. Changed the payment service to generate lifecycle events after calculating each new PaymentIntent state.
4. Changed state persistence so a PaymentIntent update, optional PaymentAttempt update, and optional outbox insert are one repository operation.
5. Added an in-memory outbox implementation with claim leases, retry scheduling, lease expiry, and worker-owned acknowledgements.
6. Added `PostgresRepository`, including CRUD for payment methods, intents and attempts, durable idempotency storage, and outbox operations.
7. Added migration `001_initial_schema.sql` for payment methods, intents, attempts, idempotency records and outbox events.
8. Added a migration runner with embedded SQL, version tracking and a transaction-scoped advisory lock.
9. Added optional pgx driver registration under the `postgres` build tag.
10. Updated application startup to choose PostgreSQL when `DATABASE_URL` is set, otherwise use memory.
11. Added Docker Compose for a local PostgreSQL + PayRail environment.
12. Added tests for event persistence, lifecycle event types and snapshots, outbox claiming/retry, and lease ownership.
13. Updated README and architecture documentation with commands, boundaries and failure cases.

## Important implementation excerpts

### Event object

`domain.OutboxEvent` contains an event ID, event type, PaymentIntent aggregate ID, full JSON payload, retry count, availability time, and delivery lease fields.

### Atomic create

`CreatePaymentIntentWithEvent` inserts the PaymentIntent and its `payment_intent.created` outbox row inside one SQL transaction.

### Atomic state transition

`SavePaymentState` updates the PaymentIntent and optionally upserts the PaymentAttempt and inserts the outbox event inside one SQL transaction. Any error rolls the transaction back.

### Outbox claim

PostgreSQL uses `FOR UPDATE SKIP LOCKED` to lock a batch of eligible event rows. This lets multiple future workers claim different events without taking the same rows. A lease expiry makes an event claimable after a worker crash.

### Durable idempotency

PostgreSQL uses a unique key on `(scope, idempotency_key)`. The first request inserts an in-progress reservation; other requests read that record to decide whether to replay, reject a changed request, or report that the first request remains in progress.

## Commands verified

- `make check`
- `go test -race ./...`
- `go build ./cmd/payrail`
- PostgreSQL-tagged source was compile-checked with the optional driver registration stubbed; the real pgx build was not run.
- Default in-memory API smoke test: health check, create PaymentMethod, create PaymentIntent, confirm and capture.

## Not verified in this environment

No Docker executable or PostgreSQL server is available here, and external Go module downloads are blocked. Therefore the actual pgx driver download, Docker image build, migrations against a live PostgreSQL server, and PostgreSQL integration behaviour still need to be exercised in a local environment using `docker compose up --build`.

## Known failure boundaries

- The idempotency reservation and the later cached HTTP response are separate database transactions. A process crash between a business operation commit and response caching leaves an in-progress key. It blocks duplicate execution but currently needs operational recovery.
- The processor call is external to PostgreSQL. A crash after the processor acts but before the local state/outbox transaction commits can leave an ambiguous outcome. Processor-side idempotency and reconciliation are still required.
- The service mutation mutex is process-local. It does not coordinate multiple PayRail replicas.
- Outbox events can be leased and retried, but no webhook delivery worker exists yet. Delivery will be at-least-once; webhook consumers must deduplicate by event ID.
