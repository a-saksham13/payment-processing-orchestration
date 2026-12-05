# PayRail architecture: implementation 03

## Scope

This milestone adds PostgreSQL persistence, database-backed idempotency, and a transactional outbox. The in-memory repository remains available for fast local development and unit tests.

## Runtime modes

- **In-memory:** `go run ./cmd/payrail`. No external database is needed. Process restart clears all state.
- **PostgreSQL:** build with `-tags postgres` and set `DATABASE_URL`, or use `docker compose up --build`. The pgx `database/sql` driver is registered only in PostgreSQL builds. Migrations are embedded in the binary and applied at startup.

## Request path

```text
HTTP request
    -> common HTTP middleware
    -> idempotency middleware
       -> database-backed reservation / replay (PostgreSQL mode)
    -> HTTP handler
    -> PaymentService
    -> Repository
       -> payment_methods
       -> payment_intents
       -> payment_attempts
       -> idempotency_records
       -> outbox_events
    -> Simulated PaymentProcessor
```

The service still serializes mutations with an in-process mutex. This protects one PayRail process, not multiple replicas. Database-level row locking or optimistic version checks are a future concurrency milestone.

## PostgreSQL schema

`internal/store/migrations/001_initial_schema.sql` creates:

- `payment_methods`: synthetic card methods used by the simulator.
- `payment_intents`: payment lifecycle state and amount fields.
- `payment_attempts`: one row per processor attempt, with a unique `(payment_intent_id, attempt_number)` constraint.
- `idempotency_records`: request fingerprints, in-progress reservations, and cached HTTP responses, keyed by `(scope, idempotency_key)`.
- `outbox_events`: event payloads and delivery metadata.
- `schema_migrations`: migration versions already applied.

The migration runner embeds SQL files, orders them by filename, and uses a transaction-scoped PostgreSQL advisory lock so multiple app instances do not simultaneously apply the same migration.

## Transactional outbox

Payment lifecycle events are produced by the service and persisted with the state transition that caused them.

Two repository operations are important:

1. `CreatePaymentIntentWithEvent` inserts the new PaymentIntent and `payment_intent.created` event in one transaction.
2. `SavePaymentState` updates the PaymentIntent, optionally inserts/updates its PaymentAttempt, and optionally inserts an outbox event in one transaction.

If any database operation fails, the transaction rolls back. This avoids a local database state change committing without its corresponding event record.

The event payload is a snapshot of the PaymentIntent at the time of the transition. Current event types include:

- `payment_intent.created`
- `payment_intent.requires_action`
- `payment_intent.payment_failed`
- `payment_intent.processing`
- `payment_intent.amount_capturable_updated`
- `payment_intent.succeeded`
- `payment_intent.canceled`

The outbox is not yet a webhook delivery system. It is a durable queue of events waiting for a future worker.

## Outbox worker contract

`OutboxRepository` exposes the worker-facing operations:

- `ClaimOutboxEvents`: lease available events to a worker. PostgreSQL uses `FOR UPDATE SKIP LOCKED`, so concurrent workers claim different rows.
- `MarkOutboxEventDelivered`: acknowledge an event only if the caller still owns its lease.
- `RetryOutboxEvent`: return a failed delivery to pending with a future `available_at` timestamp.

A lease can expire and the event can be claimed again after a worker crash. This creates at-least-once delivery semantics; webhook consumers will still need deduplication by event ID.

## Idempotency in PostgreSQL

The reservation is inserted with `ON CONFLICT DO NOTHING` against the composite primary key `(scope, idempotency_key)`. A concurrent duplicate then reads the existing row and receives one of three outcomes:

- Different request fingerprint: `409 idempotency_key_reused`.
- Same fingerprint and still in progress: `409 idempotency_key_in_use`.
- Same fingerprint and completed: replay the stored HTTP status, content type, and response body.

The record is durable and shared across app instances. However, there is an important gap: the payment operation's transaction and the middleware's later response-cache update are not yet the same transaction. If the app crashes after the operation commits but before the response is cached, the record remains in progress. This preserves duplicate-execution safety but blocks retries until recovery. It is not equivalent to exactly-once processing.

## Processor boundary

The simulated processor remains external to database transactions. No database transaction is held open while an authorization or capture request is made. This is intentional: holding a database transaction across a network call would increase lock duration and still would not make the external operation atomic with PostgreSQL.

A processor timeout can therefore leave the external outcome uncertain. Stable processor operation IDs, processor-side idempotency, and reconciliation are required to resolve that case.

## Event payload and state consistency

Each outbox payload is a serialized event envelope containing its event ID, type, creation time, and a snapshot of the PaymentIntent under `data.object`.

The event is created only after the service has calculated the new state, then inserted in the same repository transaction as that state. The outbox is append-oriented: delivery metadata changes, but the event payload itself is not rewritten.

## Current limitations

- Only simulated card PaymentMethods and processor outcomes are supported.
- PostgreSQL build support requires `-tags postgres` because the pgx driver is an optional build-tagged dependency.
- PostgreSQL integration tests have not been run in this development environment because no PostgreSQL server or Docker runtime is available.
- Payment mutation serialization is process-local; multiple PayRail replicas can still race on the same PaymentIntent.
- Idempotency response caching is a separate transaction from the payment operation; a process crash in between leaves an in-progress reservation.
- Outbox events can be claimed and retried, but a delivery worker and webhook endpoint management do not exist yet.
- Processor-side idempotency and reconciliation are not implemented.
- Refunds, ledger, disputes, settlement, payouts, and multicapture are not implemented.

## Next engineering questions

1. How should the system recover a durable idempotency reservation after a process crash without risking a duplicate payment operation?
2. Which PaymentIntent transitions must create webhook events, and what should each payload snapshot contain?
3. Why must a webhook consumer deduplicate even though the outbox row is claimed under a lease?
4. How should two PayRail replicas coordinate updates to one PaymentIntent?
5. How will processor idempotency and reconciliation resolve an authorization/capture whose response was lost?
