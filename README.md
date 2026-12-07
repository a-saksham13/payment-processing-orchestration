# Payment Processing & Orchestration Project

A small payment-processing backend project that models a PaymentIntent-style lifecycle and the reliability concerns around it.

**Current milestone:** Payment lifecycle API, PostgreSQL persistence, durable idempotency, transactional outbox, signed webhook delivery, retry/backoff, dead-lettering, and manual replay.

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
- Register webhook endpoints and subscribe to specific payment event types.
- Generate per-endpoint signing secrets and sign webhook payloads using timestamped HMAC-SHA256.
- Fan out each outbox event into one delivery record per subscribed endpoint.
- Run independent fan-out and HTTP delivery loops with bounded concurrency.
- Retry non-2xx responses and network errors using capped exponential backoff with jitter.
- Move exhausted deliveries to a dead-letter state and expose a manual replay API.
- Retain immutable delivery-attempt history, response status/body, errors, and duration.
- Validate request JSON and reject unknown fields.

## Not implemented yet

- Processor-side idempotency and reconciliation of ambiguous authorization/capture outcomes.
- Replacement of the service-wide in-process payment mutation mutex with database-level multi-instance concurrency control.
- Authentication/authorization for merchant-facing APIs, encrypted webhook-secret storage, and comprehensive production-grade SSRF controls. This project is a local learning simulator and must not be exposed as an untrusted public service.
- Real Stripe API integration or actual payment-method collection.
- Ledger, refunds, disputes, settlement, payouts, multicapture, and asynchronous payment methods.

The in-memory mode is useful for quick local learning and tests, but state disappears on restart. PostgreSQL mode is the durable path.

## Requirements

- Go 1.23 or later.
- Docker Compose (recommended for running PostgreSQL locally).
- PostgreSQL support is built with the `postgres` Go build tag and uses the pgx `database/sql` driver.

## Run locally

```bash
go test ./...
go run ./cmd/payrail
```

The API listens on `http://127.0.0.1:8080` by default. Set `HOST` and `PORT` to change the bind address. The default is loopback-only for local safety; the included Compose configuration binds inside the container while publishing the host port only on loopback. Set `LOG_LEVEL` to `debug`, `info`, `warn`, or `error`.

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

The outbox dispatcher claims events using leases, finds enabled endpoints subscribed to each event, and atomically creates one `webhook_deliveries` row per matching endpoint while marking the outbox event as `dispatched`. The outbox's `dispatched` status means fan-out is complete; it does not mean every destination has received the event.

A separate delivery worker claims individual deliveries, signs the exact event payload, and sends an HTTP POST. A 2xx response marks the delivery as `delivered`. Network errors and non-2xx responses are retried with capped exponential backoff and jitter. After the configured number of attempts, the delivery moves to `dead_letter`. A dead-letter delivery can be replayed without losing its previous attempt history.

PostgreSQL workers use `FOR UPDATE SKIP LOCKED` and per-row leases, allowing multiple PayRail instances to claim different work. This provides at-least-once delivery, not exactly-once delivery: a destination may receive a webhook even if PayRail crashes before recording the acknowledgement. Consumers must deduplicate using the stable event ID (and may also record the delivery ID).

The in-memory repository implements the same worker contract under a mutex for tests and local experiments. It cannot coordinate separate PayRail processes.

## Webhook endpoints and delivery

Create an endpoint that subscribes to successful payment events:

```bash
curl -sS http://localhost:8080/v1/webhook_endpoints \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: local-webhook-endpoint-1' \
  -d '{"url":"http://127.0.0.1:9000/webhooks","event_types":["payment_intent.succeeded"]}'
```

The creation response includes `signing_secret`. Save it: the secret is omitted from subsequent endpoint retrievals. For local development, plain HTTP is permitted only for `localhost` or a loopback IP. Other destinations must use HTTPS.

Start the included receiver in another terminal, supplying the returned secret:

```bash
WEBHOOK_SIGNING_SECRET='whsec_REPLACE_WITH_RETURNED_SECRET' go run ./cmd/webhook-receiver
```

The receiver verifies `PayRail-Signature`, then logs the event ID and delivery ID. It listens on `127.0.0.1:9000` by default and keeps a process-local set of processed event IDs to demonstrate consumer deduplication. A real consumer must persist this deduplication state alongside its business transaction.

Now create a simulated PaymentMethod, create a PaymentIntent, and confirm it using the quick-start commands below. The worker polls the outbox, creates a delivery for the subscribed endpoint, and sends the event. The receiver should log a verified webhook.

Inspect endpoint configuration and deliveries:

```bash
curl http://localhost:8080/v1/webhook_endpoints
curl http://localhost:8080/v1/webhook_endpoints/WE_REPLACE/deliveries
curl http://localhost:8080/v1/webhook_deliveries/WHD_REPLACE
curl http://localhost:8080/v1/webhook_deliveries/WHD_REPLACE/attempts
```

Disable an endpoint to stop future event fan-out, or enable it again:

```bash
curl -X POST -H 'Content-Type: application/json' -d '{}' http://localhost:8080/v1/webhook_endpoints/WE_REPLACE/disable
curl -X POST -H 'Content-Type: application/json' -d '{}' http://localhost:8080/v1/webhook_endpoints/WE_REPLACE/enable
```

To exercise the dead-letter queue, configure a low `WEBHOOK_MAX_ATTEMPTS` (for example `2`) and point the endpoint at a receiver returning a non-2xx response or an unused local port. After retries are exhausted, replay the delivery:

```bash
curl -X POST \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: replay-WHD_REPLACE-1' \
  -d '{}' \
  http://localhost:8080/v1/webhook_deliveries/WHD_REPLACE/replay
```

Only dead-letter deliveries can be replayed. Replay resets the current retry counter but retains the complete attempt history and increments `replay_count`.

### Webhook signature format

PayRail sends:

- `PayRail-Event-Id`: stable event identifier.
- `PayRail-Delivery-Id`: stable per-endpoint delivery identifier.
- `PayRail-Signature`: `t=<unix_timestamp>,v1=<hex_hmac_sha256>`.

The HMAC input is the UTF-8 timestamp, a period (`.`), and the exact raw request body bytes. Verify the signature against the raw body before parsing JSON. Receivers should enforce a timestamp tolerance and deduplicate using the event ID. Retries use the same event payload and event ID, but a new timestamped signature.

### Worker configuration

| Environment variable | Default | Purpose |
|---|---:|---|
| `WEBHOOK_POLL_INTERVAL` | `500ms` | Delay between worker batches |
| `WEBHOOK_BATCH_SIZE` | `20` | Maximum rows claimed per batch |
| `WEBHOOK_CONCURRENCY` | `10` | Concurrent HTTP deliveries per process |
| `WEBHOOK_LEASE_DURATION` | `30s` | Claim ownership duration |
| `WEBHOOK_REQUEST_TIMEOUT` | `8s` | HTTP request timeout |
| `WEBHOOK_BASE_RETRY_DELAY` | `1s` | First retry delay before jitter |
| `WEBHOOK_MAX_RETRY_DELAY` | `5m` | Backoff ceiling |
| `WEBHOOK_MAX_ATTEMPTS` | `8` | Attempts before dead-lettering |

The delivery worker does not follow HTTP redirects, preventing a signed request from being forwarded to a redirect destination. All non-2xx statuses are retried in this learning implementation.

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
| `POST` | `/v1/webhook_endpoints` | Register a signed webhook destination |
| `GET` | `/v1/webhook_endpoints` | List webhook destinations |
| `GET` | `/v1/webhook_endpoints/{id}` | Retrieve a destination (without its secret) |
| `POST` | `/v1/webhook_endpoints/{id}/enable` | Enable future event delivery |
| `POST` | `/v1/webhook_endpoints/{id}/disable` | Disable future event fan-out |
| `GET` | `/v1/webhook_endpoints/{id}/deliveries` | Inspect deliveries for a destination |
| `GET` | `/v1/webhook_deliveries/{id}` | Retrieve one delivery |
| `GET` | `/v1/webhook_deliveries/{id}/attempts` | Inspect immutable HTTP attempt history |
| `POST` | `/v1/webhook_deliveries/{id}/replay` | Replay a dead-letter delivery |

All POST endpoints require `Content-Type: application/json`. Empty-action requests should send `{}`. They accept an optional `Idempotency-Key` header.

## Project structure

```text
payrail/
├── cmd/payrail/             # Application entry point and optional pgx driver registration
├── cmd/webhook-receiver/    # Local receiver that verifies signed events and deduplicates event IDs
├── internal/
│   ├── domain/              # Payment entities, events, enums and validation
│   ├── httpapi/             # HTTP routes, JSON parsing and idempotency middleware
│   ├── processor/           # Processor interface and deterministic simulator
│   ├── service/             # Payment lifecycle and webhook endpoint services
│   ├── webhook/             # Timestamped HMAC signature creation and verification
│   ├── worker/              # Outbox fan-out and concurrent webhook delivery workers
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
- Outbox fan-out and webhook deliveries are separate stages. Both use leases; delivery retries are at-least-once and consumers must deduplicate event IDs.

## Development commands

```bash
make test
make test-race
make vet
make fmt
```
