# Payment Processing & Orchestration Project

A small payment-processing backend project that models a PaymentIntent-style lifecycle and the reliability concerns around it.

**Current milestone:** Payments API and PaymentIntent lifecycle, simulated card processor, PostgreSQL persistence, durable HTTP idempotency records, and a transactional outbox for payment lifecycle events.

## What is implemented

- Create and retrieve simulated card PaymentMethods.
- Create and retrieve PaymentIntents.
- Confirm a PaymentIntent and create a distinct PaymentAttempt record.
- Simulate successful authorization, issuer decline, 3DS-style additional action, and an ambiguous processor outcome.
- Support automatic or manual confirmation behaviour.
- Support automatic capture or a separate manual capture operation.
- Support one final capture, including a partial capture that releases the remainder in this simplified model.
- Cancel eligible, uncaptured PaymentIntents.
- Inspect attempts for a PaymentIntent.
- Accept an optional `Idempotency-Key` header on POST endpoints, replay the first response for matching retries, and reject reuse with a different request body.
- Detect concurrent requests using the same key while the first request is still running.
- Persist payment methods, PaymentIntents, attempts, idempotency records, and outbox events in PostgreSQL when configured.
- Write PaymentIntent state changes and their corresponding outbox event in the same database transaction.
- Record event types for PaymentIntent creation, authentication-required, payment failure, processing, authorization-ready-for-capture, success, and cancellation.
- Lease outbox events to workers using `FOR UPDATE SKIP LOCKED`, and support acknowledgement and retry scheduling. The delivery worker itself is a later milestone.
- Validate request JSON and reject unknown fields.

## Not implemented yet

- Webhook destination registration, signing, network delivery, retry workers, dead-letter queue UI, or replay API. The transactional outbox is present; delivery is not.
- Processor-side idempotency and reconciliation of ambiguous authorization/capture outcomes.
- Replacement of the service-wide in-process mutation mutex with database-level multi-instance concurrency control.
- Real Stripe API integration or actual payment-method collection.
- Ledger, refunds, disputes, settlement, payouts, multicapture, and asynchronous payment methods.

These are deliberate boundaries. The in-memory mode remains available for quick local learning. PostgreSQL mode is the durable path for this milestone.

## Requirements

- Go 1.23 or later.
- Docker Compose (recommended for running PostgreSQL locally).
- PostgreSQL support is built with the `postgres` Go build tag and uses the pgx `database/sql` driver.

## Run locally

```bash
go test ./...
go run ./cmd/payrail
```

The API listens on `http://localhost:8080` by default. Set `PORT` to change the port and `LOG_LEVEL` to `debug`, `info`, `warn`, or `error`.

This default command uses in-memory storage. Data is lost when the process exits.

### Run with PostgreSQL

The included Compose file starts PostgreSQL and builds PayRail with PostgreSQL support enabled. Migrations run automatically on application startup.

```bash
docker compose up --build
```

The local development database is exposed on port `5432`. The app remains available on `http://localhost:8080`.

To stop the services while retaining the database volume:

```bash
docker compose down
```

To also remove the local development database volume:

```bash
docker compose down -v
```

For a PostgreSQL instance you already run, set `DATABASE_URL` and start a build that includes the driver:

```bash
DATABASE_URL='postgres://payrail:password@localhost:5432/payrail?sslmode=disable' go run -tags postgres ./cmd/payrail
```

When `DATABASE_URL` is unset, the app uses the in-memory repository. Never use the sample Compose password outside local development.

Check health:

```bash
curl http://localhost:8080/healthz
```

## Idempotency keys

Every POST endpoint accepts an optional `Idempotency-Key` header. Clients should send a unique key for each logical mutation and reuse that same key when retrying the exact same request after a network failure.

Example:

```bash
curl -sS http://localhost:8080/v1/payment_intents \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: order-123-payment-creation' \
  -d '{
    "amount": 49900,
    "currency": "INR",
    "customer_id": "cus_demo",
    "capture_method": "automatic",
    "confirmation_method": "automatic"
  }'
```

Behaviour:

| Situation | API behaviour |
|---|---|
| First request with a new key | Executes the operation and stores its HTTP status, content type and response body |
| Same key, same endpoint and same request body after completion | Replays the original response and adds `Idempotency-Replayed: true` |
| Same key while the first request is running | Returns `409 idempotency_key_in_use` and `Retry-After: 1` |
| Same key and endpoint but a different request body | Returns `409 idempotency_key_reused` |
| No key supplied | Executes the request normally, without replay protection |

The key is scoped to the HTTP method and request URI, so the same key can be used for a different endpoint. The request fingerprint currently hashes the exact request-body bytes: retry with the same JSON body, including whitespace and property order. The first completed HTTP response is stored, including error responses.

In PostgreSQL mode, the key, request fingerprint, in-progress marker, and cached response survive process restarts and are shared across app instances. The database unique key coordinates concurrent reservations across instances.

**Crash-window limitation:** the middleware's business operation and its cached HTTP response are not yet committed in one database transaction. If the process crashes after the payment operation commits but before the response is cached, the idempotency record can remain `in_progress`. This blocks a duplicate execution, which is safer than running the payment twice, but it currently requires operational recovery. Processor-side idempotency and operation reconciliation remain separate work.


## Transactional outbox

Important PaymentIntent changes create an event, including:

- `payment_intent.created`
- `payment_intent.requires_action`
- `payment_intent.payment_failed`
- `payment_intent.processing`
- `payment_intent.amount_capturable_updated`
- `payment_intent.succeeded`
- `payment_intent.canceled`

In PostgreSQL mode, the PaymentIntent update, optional PaymentAttempt update, and outbox event insert happen in one transaction. A committed state change therefore has its event record, and a rolled-back state change does not leave an orphan event.

The outbox table also supports worker leases. Workers can claim pending events without competing for the same row, acknowledge a delivered event, or schedule a retry. A webhook sender, retry policy, dead-letter queue, signature verification, and merchant replay endpoints are not part of this milestone yet.

The in-memory repository implements the same behaviour under one lock for unit tests and lightweight experimentation.

## Quick start: automatic card payment

All amounts are integer minor units. `49900` means INR 499.00. This project currently accepts three-letter currencies but does not yet validate each currency's minor-unit rules.

### 1. Create a simulated PaymentMethod

```bash
curl -sS http://localhost:8080/v1/payment_methods \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: demo-payment-method-1' \
  -d '{
    "customer_id": "cus_demo",
    "type": "card",
    "test_scenario": "success"
  }'
```

Copy the returned `id` (for example, `pm_...`). The returned brand and last four digits are synthetic display values, not card credentials.

### 2. Create a PaymentIntent

```bash
curl -sS http://localhost:8080/v1/payment_intents \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: order-123-payment-creation' \
  -d '{
    "amount": 49900,
    "currency": "INR",
    "customer_id": "cus_demo",
    "capture_method": "automatic",
    "confirmation_method": "automatic"
  }'
```

Copy the returned PaymentIntent `id` (for example, `pi_...`). Its initial status is `requires_payment_method`.

### 3. Confirm the PaymentIntent

Replace the sample IDs with the IDs returned above:

```bash
curl -sS -X POST http://localhost:8080/v1/payment_intents/pi_REPLACE/confirm \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: order-123-confirmation-1' \
  -d '{"payment_method_id":"pm_REPLACE"}'
```

For the `success` scenario, the simulator authorizes and automatically captures the amount. The returned PaymentIntent has status `succeeded`.

### 4. Inspect the attempt history

```bash
curl -sS http://localhost:8080/v1/payment_intents/pi_REPLACE/attempts
```

## Explore different outcomes

When creating a simulated PaymentMethod, set `test_scenario` to one of:

| Scenario | Behaviour |
|---|---|
| `success` | Authorization succeeds. Automatic capture succeeds, or manual capture becomes available. |
| `decline` | The attempt is declined and the PaymentIntent returns to `requires_payment_method`, allowing a retry with another method. |
| `requires_action` | Confirmation pauses at `requires_action`. Call `complete_action` to simulate successful customer authentication. |
| `ambiguous` | The processor outcome is unknown. The PaymentIntent remains `processing`; it is intentionally not treated as a decline or success. |

Example authentication completion:

```bash
curl -sS -X POST http://localhost:8080/v1/payment_intents/pi_REPLACE/complete_action \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: order-123-authentication-1' \
  -d '{}'
```

With automatic confirmation, the service continues authorization after the simulated action. With manual confirmation, it returns to `requires_confirmation`; call `confirm` again with the same PaymentMethod ID and a new idempotency key for the new logical confirmation operation.

## Explore manual capture

Create a PaymentIntent with:

```json
{
  "amount": 49900,
  "currency": "INR",
  "customer_id": "cus_demo",
  "capture_method": "manual",
  "confirmation_method": "automatic"
}
```

After a successful confirmation, the PaymentIntent becomes `requires_capture` and `amount_capturable` is `49900`.

Capture the full authorized amount by sending `{}`:

```bash
curl -sS -X POST http://localhost:8080/v1/payment_intents/pi_REPLACE/capture \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: order-123-capture-1' \
  -d '{}'
```

Or capture a partial amount, for example INR 420.00:

```bash
curl -sS -X POST http://localhost:8080/v1/payment_intents/pi_REPLACE/capture \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: order-123-capture-1' \
  -d '{"amount_to_capture":42000}'
```

This version models a single final capture. After capture, the PaymentIntent becomes `succeeded` and any uncaptured remainder is treated as released. Multicapture is out of scope.

## API endpoints

| Method | Endpoint | Purpose |
|---|---|---|
| `GET` | `/healthz` | Health check |
| `POST` | `/v1/payment_methods` | Create a simulated card PaymentMethod |
| `GET` | `/v1/payment_methods/{id}` | Retrieve a PaymentMethod |
| `POST` | `/v1/payment_intents` | Create a PaymentIntent |
| `GET` | `/v1/payment_intents/{id}` | Retrieve a PaymentIntent |
| `GET` | `/v1/payment_intents/{id}/attempts` | List individual payment attempts |
| `POST` | `/v1/payment_intents/{id}/confirm` | Confirm or re-confirm a PaymentIntent |
| `POST` | `/v1/payment_intents/{id}/complete_action` | Complete the simulated authentication step |
| `POST` | `/v1/payment_intents/{id}/capture` | Capture an authorized payment |
| `POST` | `/v1/payment_intents/{id}/cancel` | Cancel an eligible PaymentIntent |

All POST endpoints require `Content-Type: application/json`. Empty-action requests should send `{}`. They accept an optional `Idempotency-Key` header.

## Project structure

```text
payrail/
├── cmd/payrail/             # Application entry point and optional pgx driver registration
├── internal/
│   ├── domain/              # Payment entities, events, enums and validation
│   ├── httpapi/             # HTTP routes, JSON parsing and idempotency middleware
│   ├── processor/           # Processor interface and deterministic simulator
│   ├── service/             # Payment lifecycle orchestration and event creation
│   └── store/               # In-memory and PostgreSQL repositories, outbox and migrations
│       └── migrations/      # Versioned PostgreSQL schema migrations
├── docs/                    # Architecture and implementation notes
├── examples/                # Example API requests
├── docker-compose.yml       # Local PostgreSQL + PayRail environment
├── Dockerfile
├── .env.example
├── Makefile
└── go.mod
```

## Design boundaries

- `PaymentIntent` models the overall payment lifecycle; `PaymentAttempt` records each attempt separately.
- Confirmation, authorization, and capture are separate operations in the service design.
- A declined attempt can be retried using the same PaymentIntent and a different PaymentMethod.
- A timeout/ambiguous processor result is not automatically a decline. The system keeps it in `processing` pending reconciliation.
- Idempotency is scoped by HTTP method and request URI. The request body fingerprint prevents accidentally reusing a key for a different mutation.
- PostgreSQL transactions make local PaymentIntent/PaymentAttempt/outbox writes atomic. The service still has an in-process mutation lock; safe multi-instance payment mutation coordination is future work.
- PostgreSQL idempotency reservations are shared across instances, but the payment operation and cached HTTP response are not yet one atomic unit. A crash in that gap leaves a durable in-progress key that blocks duplicate execution until operational recovery.
- Outbox rows are persisted and leaseable, but no worker sends webhooks yet.

## Development commands

```bash
make test
make vet
make fmt
```
