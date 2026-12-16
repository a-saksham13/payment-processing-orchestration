# Payment Processing & Orchestration Project

**A payment orchestration and financial-ledger system, implemented in Go.**

PayRail models the parts of a payment platform that are easy to overlook in a simple `charge()` endpoint: payment state transitions, processor ambiguity, idempotent requests, durable event publication, webhook delivery, reconciliation, ledger accounting, refunds, settlement, payouts, and concurrent workers.

## What PayRail does

A merchant-facing HTTP API creates a PaymentIntent. The service coordinates authorization and capture through a processor adapter, persists state in a repository, records financial postings, and writes events to a transactional outbox. Background workers fan events out to webhook destinations and reconcile processor operations whose outcomes were ambiguous.

```mermaid
flowchart LR
    C[Merchant client] --> API[HTTP API]
    API --> S[Payment and financial services]
    S <--> R[(Repository)]
    S <--> P[Simulated processor]
    R --> O[Transactional outbox]
    O --> W[Webhook workers]
    W --> H[Merchant webhook receiver]
    RW[Reconciliation worker] <--> R
    RW <--> P
```

The application can use either in-memory storage or PostgreSQL. PostgreSQL mode is the durable, multi-instance path; in-memory mode is convenient for quick experiments and unit tests.

## Implemented capabilities

| Area | Included behavior |
|---|---|
| Payment lifecycle | PaymentMethods, PaymentIntents, separate attempts, authorization, automatic/manual capture, cancellation, simulated declines and additional action |
| Request safety | Optional POST idempotency keys, request-body fingerprinting, replayed responses and in-progress conflict detection |
| Persistence | In-memory and PostgreSQL repositories, version-based optimistic concurrency and versioned SQL migrations |
| Event delivery | Transactional outbox, endpoint subscriptions, timestamped HMAC-SHA256 signatures, retries, dead-lettering and replay |
| Financial core | Capture records, configurable illustrative fee, append-only double-entry journals and ledger-derived balances |
| Money movement | Full/partial refunds, pending refund reservations, settlement batches and simulated payouts |
| Recovery | Processor operation lookup, response-loss fault injection, worker claims/leases and persisted exponential retry backoff |
| Operations | Health endpoint, Prometheus text metrics, deterministic E2E runner and an HTTP load-test client |

The simulated processor supports four card scenarios: `success`, `decline`, `requires_action`, and `ambiguous`. They make lifecycle and failure-recovery paths reproducible without external payment credentials.

## Quick start

### Requirements

- Go **1.25 or later** (the `go.mod` file declares Go 1.25.0).
- Docker with Docker Compose v2 for the PostgreSQL-backed setup.
- PowerShell 5.1 or 7 for the included Windows E2E runner; PowerShell 7 is recommended.

### Option A: run in memory

From the repository root:

```bash
go mod download
go test ./...
go run ./cmd/payrail
```

The API listens on `http://127.0.0.1:8080`. This mode uses an in-memory repository, so application data is lost when the process exits. If you copied `.env.example` to `.env`, leave `DATABASE_URL` empty or comment it out for this in-memory command; a non-empty database URL requires a PostgreSQL-enabled build.

Check the service:

```bash
curl http://127.0.0.1:8080/healthz
```

Expected response:

```json
{"service":"payrail","status":"ok"}
```

### Option B: run with PostgreSQL

The Compose setup starts PostgreSQL and a PostgreSQL-enabled PayRail API. The API is published to the host on loopback only (`127.0.0.1:8080`), and the database is published on `127.0.0.1:5432`.

```bash
docker compose up --build
```

Migrations run automatically at API startup. To stop the containers while keeping the database volume:

```bash
docker compose down
```

To remove the local development database volume as well:

```bash
docker compose down -v
```

The Compose credentials are deliberately simple local-development values. Do not reuse them outside this environment. For an existing PostgreSQL server outside Compose, build with the PostgreSQL tag and set `DATABASE_URL`:

```bash
DATABASE_URL="postgres://payrail:password@localhost:5432/payrail?sslmode=disable" go run -tags postgres ./cmd/payrail
```

### Configuration

Copy `.env.example` to `.env` and change values as needed. The application loads `.env` when present and also reads environment variables from the process environment. The main settings are:

| Variable | Default | Purpose |
|---|---:|---|
| `HOST` | `127.0.0.1` | API bind address; loopback is the safe local default |
| `PORT` | `8080` | API port |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, or `error` |
| `DATABASE_URL` | unset | When set, selects PostgreSQL storage in a binary built with the `postgres` tag |
| `PROCESSING_FEE_BPS` | `290` | Illustrative simulated fee in basis points; `290` = 2.90% |
| `RECONCILIATION_POLL_INTERVAL` | `5s` | Reconciliation worker polling interval |
| `RECONCILIATION_BATCH_SIZE` | `100` | Maximum reconciliation candidates per pass |
| `WEBHOOK_POLL_INTERVAL` | `500ms` | Webhook worker polling interval |
| `WEBHOOK_MAX_ATTEMPTS` | `8` | Delivery attempts before dead-lettering |
| `PAYRAIL_ENABLE_FAULT_INJECTION` | `false` | Enables the loopback-only response-loss test endpoint |

Webhook worker concurrency, timeouts, leases and retry delays are also configurable. The full list is in [`.env.example`](.env.example) and [`scripts/README.md`](scripts/README.md).

## Try a payment

The API uses integer minor units for amounts. For INR, `49900` means ₹499.00.

1. Create a simulated card PaymentMethod.
2. Create a PaymentIntent for the same customer.
3. Confirm the PaymentIntent using that PaymentMethod.
4. Retrieve the PaymentIntent and its attempt history.

The following commands can be used in a shell with `curl`:

```bash
curl -sS http://127.0.0.1:8080/v1/payment_methods \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: demo-pm-001' \
  -d '{"customer_id":"cus_demo","type":"card","test_scenario":"success"}'
```

Use the returned `pm_...` ID in the next request:

```bash
curl -sS http://127.0.0.1:8080/v1/payment_intents \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: demo-pi-001' \
  -d '{"amount":49900,"currency":"INR","customer_id":"cus_demo","capture_method":"automatic","confirmation_method":"automatic"}'
```

Then confirm with the returned `pi_...` ID and `pm_...` ID:

```bash
curl -sS -X POST http://127.0.0.1:8080/v1/payment_intents/pi_REPLACE/confirm \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: demo-confirm-001' \
  -d '{"payment_method_id":"pm_REPLACE"}'
```

The full API contract, state transitions, response schemas, webhook signatures and end-to-end financial examples are in the [API reference](docs/api.md). Ready-to-run HTTP examples are also provided in [`examples/requests.http`](examples/requests.http) and [`examples/reliability.http`](examples/reliability.http).

## Understand the design

| Document | Read it for |
|---|---|
| [Architecture](docs/architecture.md) | Components, payment lifecycle, outbox, reconciliation and ledger flows |
| [Design decisions](docs/design-decisions.md) | Why the system uses attempts, idempotency, CAS updates, leases, an outbox and an append-only ledger |
| [API reference](docs/api.md) | Every HTTP endpoint with request and response examples |
| [Benchmarking guide](docs/benchmarking.md) | How to run reliable local load and concurrency experiments |
| [Benchmark results](docs/benchmark-results.md) | The recorded December 16, 2026 E2E benchmark and an older exploratory baseline |
| [E2E runner guide](scripts/README.md) | Windows test automation, options and result-bundle contents |
| [Implementation notes](docs/) | Chronological notes explaining changes made during development |

## Tests and development commands

```bash
make test       # go test ./...
make test-race  # go test -race ./...
make vet        # go vet ./...
make fmt        # gofmt -w ./cmd ./internal
make check      # format, test and vet
```

For the optional PostgreSQL repository integration tests, start a disposable PostgreSQL database and set `PAYRAIL_TEST_DATABASE_URL`:

```bash
PAYRAIL_TEST_DATABASE_URL='postgres://payrail:password@localhost:5432/payrail_test?sslmode=disable' \
  go test -tags postgres ./internal/store
```

The full Windows workflow is automated by:

```powershell
Set-ExecutionPolicy -Scope Process -ExecutionPolicy Bypass
.\scripts\Invoke-PayRailE2E.ps1
```

The runner provisions isolated databases, executes Go checks and payment scenarios, restarts the API to test PostgreSQL persistence, captures metrics and runs a warm-up plus repeated HTTP load-test sweep. See [`scripts/README.md`](scripts/README.md) before using its cleanup options.

## Repository map

```text
.
├── cmd/
│   ├── payrail/             # API entry point and optional PostgreSQL driver registration
│   ├── webhook-receiver/    # Example receiver that verifies signatures and deduplicates event IDs
│   └── loadtest/            # External-client-style HTTP benchmark
├── internal/
│   ├── domain/              # Payment, attempt, event and financial domain types
│   ├── httpapi/             # HTTP routes, request validation and idempotency middleware
│   ├── observability/       # Prometheus-compatible metrics
│   ├── processor/           # Processor interface and deterministic simulator
│   ├── service/             # Payment, webhook, reconciliation and financial workflows
│   ├── store/               # In-memory/PostgreSQL repositories and SQL migrations
│   ├── webhook/             # HMAC signature creation and verification
│   └── worker/              # Outbox fan-out, delivery and reconciliation workers
├── docs/                    # Architecture, API, decisions, benchmarks and history
├── examples/                # HTTP request collections
├── scripts/                 # Windows E2E runner and instructions
├── benchmarks/              # Historical raw benchmark JSON artifacts
├── docker-compose.yml
├── Dockerfile
├── Makefile
└── go.mod
```

## Explicit boundaries

This frozen version intentionally does **not** include:

- A real Stripe or other payment-service-provider integration.
- Real card collection, card data storage or real-money processing.
- Merchant authentication, authorization, tenant isolation or API-key management.
- Production-grade webhook-secret encryption/rotation or comprehensive SSRF protections.
- Bank settlement, real payouts, disputes, chargebacks, reserves or payout failures.
- Multi-capture, subscriptions, asynchronous payment methods or FX conversion.

There is one demo merchant (`merch_demo`). The simulated processor is deterministic, but its operation lookup cache is process-local. Stable operation IDs are derived from idempotency keys. See [Design boundaries and decisions](docs/design-decisions.md#adr-010--keep-the-financial-domain-explicitly-simulated).
