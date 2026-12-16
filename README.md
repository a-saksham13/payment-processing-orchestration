# Payment Processing & Orchestration Project

A payment-processing backend project that models a PaymentIntent-style lifecycle and the reliability concerns around it.

**Current milestone:** Payment lifecycle API, PostgreSQL persistence, durable idempotency, transactional outbox, signed webhook delivery, retry/backoff, dead-lettering, double-entry financial ledger, refunds, settlement and payout simulation, processor-operation reconciliation for payments and refunds, durable worker leases, retry backoff, idempotent refund finalization, controlled failure injection, Prometheus-compatible metrics, optimistic PaymentIntent concurrency, concurrency tests, and an HTTP load-test harness.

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
- Record each successful capture with gross amount, illustrative processing fee, net proceeds, and settlement metadata.
- Post append-only, double-entry ledger journals and derive merchant balances from ledger postings.
- Create full and partial refunds with a reservation journal before calling the idempotent simulated processor.
- Preserve pending refund reservations when the processor outcome is ambiguous.
- Create immediate settlement batches that move pending funds to available, with stale-snapshot validation.
- Create payout records that reserve available funds and support an explicit simulated paid transition.
- Inspect captures, refunds, balances, ledger journals, settlement batches, and payouts through the API.
- Validate that each journal is both balanced and posted to the exact expected accounts and amounts.
- Reconcile ambiguous authorization, capture, and refund outcomes by looking up stable processor operation keys.
- Inject one-shot response-loss failures after the simulated processor records successful operations.
- Expose bounded-cardinality Prometheus text metrics for API requests, webhook delivery, worker failures, and reconciliation.
- Run reconciliation as a separate background loop alongside webhook fan-out and delivery.
- Persist a reconciliation eligibility time before each processor call, so active API operations are not immediately picked up by background recovery.
- Claim eligible PostgreSQL reconciliation candidates with expiring owner leases and `FOR UPDATE SKIP LOCKED`, preventing multiple worker instances from claiming the same operation.
- Apply persisted exponential retry backoff to unresolved payment and refund reconciliation, starting at 5 seconds and capped at 5 minutes.
- Give refund reservations a 30-second reconciliation grace period so the worker cannot race the API processor call; ambiguous API outcomes become eligible immediately.
- Claim due pending refunds with PostgreSQL `FOR UPDATE SKIP LOCKED` and two-minute owner/expiry leases.
- Make refund completion idempotent for the same processor reference, so concurrent API and worker finalizers cannot append a second ledger journal or outbox event.
- Derive simulated processor object IDs from operation idempotency keys, so the same logical authorization/capture/refund retains its identifiers across PayRail restarts.
- Preserve capture-persistence stage, SQLSTATE, and constraint diagnostics in server logs while keeping HTTP error responses sanitized.
- Use a `PaymentIntent.version` compare-and-swap check in repository updates so stale writes from separate service instances are rejected.
- Exercise cross-instance confirmation, reconciliation, and refund races with deterministic concurrency tests.
- Run an external-client-style HTTP load test with configurable duration/concurrency and P50/P95/P99 latency reporting.
- Validate request JSON and reject unknown fields.

## Not implemented yet

- Integration with a real processor's idempotency and lookup APIs. The simulated processor's lookup cache remains process-local, but its provider-side identifiers are deterministically derived from operation idempotency keys, so a retry after PayRail restarts reproduces the same IDs. This is a local simulation, not a substitute for a real PSP's durable idempotency/lookup contract.
- Authentication/authorization for merchant-facing APIs, encrypted webhook-secret storage, and comprehensive production-grade SSRF controls. This project is a local learning simulator and must not be exposed as an untrusted public service.
- Real Stripe API integration or actual payment-method collection.
- Disputes, chargebacks, reserves, payout failures, multicapture, and asynchronous payment methods.
- Real bank settlement/payout integration and production accounting controls.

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

The included Compose file starts PostgreSQL and builds PayRail with PostgreSQL support enabled. Migrations run automatically on application startup, including refund reconciliation eligibility, leases and retry metadata. PostgreSQL initialization uses a 10-second connection-ping budget followed by a separate 60-second schema-migration budget; the application startup context allows both stages to complete.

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

## One-command manual end-to-end test (Windows)

The repository includes `scripts/Invoke-PayRailE2E.ps1`. It automates the local checks that would otherwise require many manual API calls: PostgreSQL startup and migrations, API idempotency, payment lifecycle variants, capture/refund/ledger/settlement/payout, signed webhooks, retry/dead-letter/replay, processor response-loss reconciliation, PostgreSQL persistence across an API restart, ledger SQL invariants, metrics capture, and a warm-up plus repeated HTTP benchmark sweep.

### Requirements

- Windows PowerShell 5.1 or PowerShell 7 (PowerShell 7 is recommended).
- Go 1.23 or later, available on `PATH`.
- Docker Desktop running, with Docker Compose available.
- The first run needs access to the Go module proxy so `go mod tidy` can download the PostgreSQL driver and create `go.sum`.
- Local TCP port 5432 must be available for the Compose PostgreSQL service. The script chooses free local ports for PayRail and the sample webhook receivers.

### Run everything

Open PowerShell in the extracted project directory and run:

```powershell
Set-ExecutionPolicy -Scope Process -ExecutionPolicy Bypass
.\scripts\Invoke-PayRailE2E.ps1
```

Or, from PowerShell 7:

```powershell
pwsh -NoProfile -ExecutionPolicy Bypass -File .\scripts\Invoke-PayRailE2E.ps1
```

The script builds the PostgreSQL-enabled API, receiver, and load-test tool; starts only the Compose `postgres` service; creates two uniquely named databases (one for the E2E run and one for the PostgreSQL integration test); runs Go checks; starts PayRail and local webhook receivers; runs the end-to-end scenarios; captures application/receiver logs, HTTP request/response transcript, Prometheus metrics, database inspections, and repeated benchmark JSON/median summaries; then creates one results ZIP. PostgreSQL ping and migration work have separate deadlines, and PayRail startup has a matching outer deadline. Scalar PostgreSQL assertions are parsed from tuples-only output, and an unsuccessful race build captures the Go/C toolchain plus a verbose `-x` diagnostic rerun.

### Output to upload

At the end, the script prints a path similar to:

```text
test-results\PayRail-E2E-Results-20261209-123456-789.zip
```

**Upload that ZIP to the PayRail conversation.** It contains `summary.md` and `summary.json` with pass/fail results, plus the logs and raw evidence needed to investigate failures. Generated webhook signing secrets are redacted from the HTTP transcript. The test data is synthetic.

### Useful options

```powershell
# Faster run: skip the Go test suite and the benchmark sweep
.\scripts\Invoke-PayRailE2E.ps1 -SkipUnitTests -SkipBenchmarks

# Run three 30-second measurements per concurrency, each after a 5-second warm-up
.\scripts\Invoke-PayRailE2E.ps1 -BenchmarkWarmupSeconds 5 -BenchmarkDurationSeconds 30 -BenchmarkRepetitions 3 -BenchmarkConcurrency 1,5,10,25

# Remove only the two uniquely named test databases at the end
.\scripts\Invoke-PayRailE2E.ps1 -DropTestDatabases

# Also stop the Compose PostgreSQL container after the run (the volume is retained)
.\scripts\Invoke-PayRailE2E.ps1 -StopPostgresWhenDone
```

### Safety and cleanup

- The script does **not** use `docker compose down -v` and does not remove the existing Compose volume.
- By default, it leaves PostgreSQL running and retains the two uniquely named test databases so you can inspect them after the run.
- Use `-DropTestDatabases` to delete only those two named databases after the evidence has been captured.
- Use `-StopPostgresWhenDone` to stop the PostgreSQL container without deleting its volume.
- The script starts PayRail on loopback and enables the local fault-injection endpoint only for this isolated test process. It does not expose PayRail on the network.
- It never uses real cards, customer data, Stripe credentials, or real money.
- If a stage fails, the script records the failure, continues with other stages where possible, writes the available evidence bundle, and exits with code 1. Upload the ZIP even for a partial run.

For the complete scenario list and implementation boundaries, see `scripts/README.md`.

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


## Reliability, reconciliation, metrics, and failure injection

PayRail runs a reconciliation loop alongside the webhook worker. It claims bounded sets of eligible `processing` PaymentIntents and due `pending` refunds. Both operation types have a persisted `reconcile_after` eligibility timestamp and a two-minute worker lease. A refund reservation is committed with a 30-second grace period before the API calls the processor, keeping the worker away from an ordinarily active request. If that processor call returns an ambiguous result, the API marks the reservation immediately eligible because the API processor call has finished. If reconciliation remains unresolved or encounters an error, the worker releases its claim and persists exponential backoff from 5 seconds up to a 5-minute cap. `reconciliation_failures` is worker metadata and does not change the payment/refund financial state.

Eligible PostgreSQL PaymentIntents and pending refunds are claimed atomically with `FOR UPDATE SKIP LOCKED` and an owner/expiry lease. Eligibility and ownership are separate: `reconcile_after` determines when work may begin, while the lease determines which worker owns it. Claims are released after a pass; a crashed worker's lease expires and allows recovery. The in-memory repository mirrors this behaviour under its mutex for tests. A refund finalizer also treats a second completion with the same processor reference as an idempotent no-op; a different processor reference remains a conflict. This guards the ledger and outbox transaction even if an API request and a worker overlap after the grace period.

For each eligible candidate the worker queries the processor adapter using the same stable operation key used when the operation was first submitted:

- Authorization: the PaymentAttempt ID.
- Capture: `<payment_intent_id>/capture/1`.
- Refund: the Refund ID.

Before each authorization or capture request, PayRail commits a `processing` state with a stable operation key; for captures it also stores the exact requested amount. Before a refund request, it commits the refund reservation and stable Refund ID. Reconciliation first looks up the processor result. If no record exists, it re-submits the exact same operation using the same idempotency key, which safely covers a process crash after the local pre-operation commit but before the request reached the processor. If the retry remains ambiguous, PayRail leaves the operation unresolved rather than inventing a decline or success. This relies on the external processor honoring idempotency keys.

The simulated processor supports one-shot post-success response loss. It stores an operation result, then returns an error as though the network response disappeared. Reconciliation can then look up the stored result. To enable the local-only fault endpoint, run with `PAYRAIL_ENABLE_FAULT_INJECTION=true` while `HOST` is a loopback address. The endpoint is:

```http
POST /debug/faults
Content-Type: application/json

{"operation":"capture","count":1}
```

Allowed operations are `authorize`, `capture`, and `refund`. The next successful operation of that kind loses its response after the simulator stores the result. Do not enable this endpoint on a network-accessible bind address.

Metrics are exposed in Prometheus text format at `GET /metrics`. They include bounded route/method/status HTTP counts, webhook attempt outcomes and durations, retry/dead-letter counts, reconciliation runs and outcomes, worker errors, and scheduled fault injections. Resource IDs, raw paths, customer data, and payment amounts are deliberately excluded from labels.

Configuration:

- `RECONCILIATION_POLL_INTERVAL` (default `5s`)
- `RECONCILIATION_BATCH_SIZE` (default `100`)
- `PAYRAIL_ENABLE_FAULT_INJECTION` (default `false`, loopback-only)

The simulator's operation lookup cache is process-local, but deterministic provider-side object IDs are derived from each operation's idempotency key so they do not collide with persisted records after a PayRail restart. A real PSP must provide its own durable idempotency and lookup guarantees. Production alerting and lease-renewal for unusually long reconciliation handlers remain future work. PaymentIntent writes use an optimistic `version` compare-and-swap check, introduced by migration `006_payment_intent_versions.sql`. Migration `007_reconciliation_claims.sql` adds payment eligibility and worker lease fields/indexes; migration `008_reconciliation_failure_backoff.sql` persists payment reconciliation failure counts; migration `009_refund_reconciliation_claims.sql` adds the corresponding refund eligibility, lease and retry metadata/indexes. A `processing` PaymentIntent and `pending_capture_amount` record the operation before the processor call; migration `005_pending_capture_recovery.sql` stores the exact amount needed to replay an uncertain partial capture.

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
| `GET` | `/v1/payment_intents/{id}/capture` | Retrieve gross, fee, net, and settlement capture record |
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
| `POST` | `/v1/refunds` | Create a full or partial refund |
| `GET` | `/v1/refunds/{id}` | Retrieve a refund |
| `GET` | `/v1/payment_intents/{id}/refunds` | List refunds for a PaymentIntent |
| `GET` | `/v1/balance` | Inspect pending, available, refund-reserved, and payout-in-transit balances |
| `GET` | `/v1/ledger/journals` | Inspect append-only journal entries |
| `POST` | `/v1/settlement_batches` | Simulate moving pending funds to available |
| `GET` | `/v1/settlement_batches/{id}` | Retrieve a settlement batch |
| `POST` | `/v1/payouts` | Reserve available funds for payout |
| `GET` | `/v1/payouts/{id}` | Retrieve payout status |
| `POST` | `/v1/payouts/{id}/mark_paid` | Complete the simulated payout

All POST endpoints require `Content-Type: application/json`. Empty-action requests should send `{}`. They accept an optional `Idempotency-Key` header.

## Latest reliability changes

See [`docs/implementation-12-changes.md`](docs/implementation-12-changes.md) for PostgreSQL retry timestamp typing and race-toolchain diagnostics, and [`docs/implementation-13-changes.md`](docs/implementation-13-changes.md) for refund reconciliation claims, backoff and idempotent finalization.

## Project structure

```text
payrail/
├── cmd/payrail/             # Application entry point and optional pgx driver registration
├── cmd/webhook-receiver/    # Local receiver that verifies signed events and deduplicates event IDs
├── cmd/loadtest/            # External-client-style payment API load-test tool
├── internal/
│   ├── domain/              # Payment entities, events, enums and validation
│   ├── httpapi/             # HTTP routes, JSON parsing and idempotency middleware
│   ├── observability/       # Bounded-cardinality Prometheus metrics
│   ├── processor/           # Processor interface and deterministic simulator
│   ├── service/             # Payment lifecycle, webhook, refund, ledger, and payout workflows
│   ├── webhook/             # Timestamped HMAC signature creation and verification
│   ├── worker/              # Outbox fan-out, webhook delivery, and reconciliation workers
│   └── store/               # In-memory and PostgreSQL repositories, ledger, outbox, and migrations
│       └── migrations/      # Versioned PostgreSQL schema migrations
├── docs/                    # Architecture, implementation notes, and benchmark guides
├── benchmarks/              # Raw benchmark JSON artifacts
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
- PostgreSQL transactions make local PaymentIntent/PaymentAttempt/outbox writes atomic. PaymentIntent mutations use optimistic concurrency: updates match the previously read `version` and increment it, so stale writers receive a conflict across separate PayRail instances.
- PostgreSQL idempotency reservations are shared across instances, but the payment operation and cached HTTP response are not yet one atomic unit. A crash in that gap leaves a durable in-progress key that blocks duplicate execution until operational recovery.
- Outbox fan-out and webhook deliveries are separate stages. Both use leases; delivery retries are at-least-once and consumers must deduplicate event IDs.
- Reconciliation workers claim eligible PostgreSQL PaymentIntents and pending refunds using `FOR UPDATE SKIP LOCKED` and two-minute owner/expiry leases. The persisted `reconcile_after` timestamp prevents fresh API operations from being immediately reconciled; unresolved/failed work is rescheduled with exponential backoff (5 seconds to 5 minutes). Refund completion is idempotent for the same processor reference. Claims are not renewed for unusually long handlers.

## Development commands

```bash
make test
make test-race
make vet
make fmt
go build ./cmd/loadtest
```

## Load testing and reliability experiments

The separate `cmd/loadtest` client exercises PaymentIntent creation and confirmation over HTTP. Start PayRail in one terminal, then run:

```bash
go run ./cmd/loadtest -warmup 5s -duration 30s -concurrency 10 -json benchmark-results.json
```

See [`docs/benchmarking.md`](docs/benchmarking.md) for concurrency sweeps, the exploratory local results, and the PostgreSQL integration-test command. The load test measures the local simulator, not a real processor or production capacity.

## Captures, ledger, refunds, settlement, and payouts

The financial core uses one simulated merchant account, `merch_demo`, so you can inspect the accounting without introducing authentication or multi-tenant authorization yet. All amounts are integer minor units. For example, `49900` means INR 499.00.

The simulated processing fee defaults to 290 basis points (2.90%). Set `PROCESSING_FEE_BPS=0` to disable it, or choose another integer from `0` to `10000`.

A successful capture creates a `captures` row and an append-only double-entry journal in the same database transaction as the PaymentIntent update and `payment_intent.succeeded` outbox event. With the default fee, a captured INR 499.00 payment is posted as:

| Account | Debit | Credit |
|---|---:|---:|
| Processor clearing | 49900 | - |
| Merchant pending | - | 48453 |
| Processing fee revenue | - | 1447 |

The journal balances: total debits equal total credits. Merchant balances are derived from ledger postings; they are not mutable counters.

### Captures

Retrieve the capture record for a PaymentIntent. It includes the gross captured amount, simulated fee, net merchant proceeds, and settlement batch (once settled):

```bash
curl http://localhost:8080/v1/payment_intents/pi_REPLACE/capture
```

### Refunds

Create a partial refund (amount is in minor units):

```bash
curl -sS http://localhost:8080/v1/refunds \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: order-123-refund-1' \
  -d '{
    "payment_intent_id": "pi_REPLACE",
    "amount": 10000,
    "reason": "requested_by_customer"
  }'
```

Supported reasons are `requested_by_customer`, `duplicate`, and `fraudulent`. Omit `amount` or use `0` to refund the remaining captured amount. A refund cannot exceed `amount_received - amount_refunded - amount_refund_pending`.

Refunds reserve merchant funds first. The reservation moves the amount from pending/available merchant balance into `merchant_refund_payable`. The simulated processor is then called using the refund ID as its idempotency key. On success, a second journal moves the reserved amount out of `merchant_refund_payable` and reduces processor clearing. This two-stage design means an ambiguous processor response leaves the refund in `pending` with funds reserved; it does not incorrectly report a failure or make those funds available for payout.

Inspect a refund and a PaymentIntent's refund history:

```bash
curl http://localhost:8080/v1/refunds/RE_REPLACE
curl http://localhost:8080/v1/payment_intents/pi_REPLACE/refunds
```

The refund API returns `201 Created` when the simulated processor completes synchronously, or `202 Accepted` when the result remains pending/unknown.

### Balance and ledger inspection

```bash
curl 'http://localhost:8080/v1/balance?currency=INR'
curl 'http://localhost:8080/v1/ledger/journals?currency=INR'
```

The balance response separates:

- `pending`: captured merchant funds not yet included in a settlement batch.
- `available`: funds that have been moved through the settlement simulation and can be requested for payout.
- `refunds_pending`: funds reserved for refunds whose processor outcome has not yet been finalized.
- `in_transit`: funds reserved for a payout that has not yet been marked paid.

The ledger endpoint returns journal entries and their debit/credit lines. Ledger journals are append-only in the application: no API updates or deletes journal entries.

### Settlement batches

Run a settlement simulation for the merchant's current positive pending ledger balance:

```bash
curl -sS http://localhost:8080/v1/settlement_batches \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: settlement-INR-1' \
  -d '{"currency":"INR"}'
```

The batch records the amount and count of unsettled capture records it groups. Its journal debits `merchant_pending` and credits `merchant_available`. The amount is based on the current pending ledger balance, so refunds reserved before settlement reduce the amount moved into available balance. The simulation completes the batch immediately; it does not model real-world clearing windows, bank holidays, or network settlement files.

Retrieve a batch:

```bash
curl http://localhost:8080/v1/settlement_batches/SB_REPLACE
```

### Payout records

Create a payout for a specific amount, or omit/zero the amount to request the entire positive available balance:

```bash
curl -sS http://localhost:8080/v1/payouts \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: payout-INR-1' \
  -d '{"currency":"INR","amount":10000,"destination":"bank_demo"}'
```

Creating the payout moves funds from `merchant_available` to `merchant_payout_in_transit`. This reserves the funds so another payout cannot spend them. Since there is no bank integration, use the explicit simulation endpoint to mark the payout as paid:

```bash
curl -X POST http://localhost:8080/v1/payouts/PO_REPLACE/mark_paid \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: payout-INR-1-mark-paid' \
  -d '{}'
```

The completion journal debits `merchant_payout_in_transit`, credits processor clearing, and writes the `payout.paid` outbox event. Retrieve the payout with `GET /v1/payouts/{id}`.

### Accounting model and current boundaries

- Captures use one final capture per PaymentIntent. Multicapture is not implemented.
- The processing fee is a configurable percentage in basis points, rounded half-up to the currency's minor unit. There is no fixed fee component.
- The simulated processor's capture and refund operations are idempotent by stable operation key and reject reuse of a key with different parameters.
- Refund reservation debits pending funds first, then available funds. A refund can make available balance negative when the merchant must fund a refund beyond net proceeds (for example, because the original processing fee was withheld).
- Settlement is a manual, immediate simulation that transfers the current positive pending ledger balance to available.
- Payout creation reserves available funds; `mark_paid` simulates the later external bank transfer.
- The project has one demo merchant ID (`merch_demo`). Merchant authentication, authorization, onboarding, and isolation are not implemented. Do not expose these financial APIs to untrusted callers.
- The ledger is append-only through the application interfaces, but this is a learning system, not a production accounting platform. It does not yet implement chargebacks, reserves, negative-balance recovery, payout failures, tax treatment, reconciliation with bank statements, or production-grade processor idempotency recovery.
