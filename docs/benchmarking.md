# Benchmarking and reliability experiments

PayRail includes an HTTP load generator and a Windows PowerShell end-to-end runner. This guide explains what they measure and how to reproduce a run without confusing a local simulator benchmark with production capacity.

## 1. What the benchmark measures

`cmd/loadtest` behaves like an external merchant client. It provisions one simulated successful card PaymentMethod per worker before the measurement begins. Each worker then repeatedly creates an automatic-capture PaymentIntent and confirms it through the HTTP API.

The report separates:

- setup duration (PaymentMethod provisioning);
- optional warm-up duration and warm-up drain;
- the configured measurement window;
- time spent draining workflows already in progress when the measurement window closes;
- total invocation duration.

It reports successful completed payments per second, API requests per second, failed operations, end-to-end payment latency percentiles, and separate create/confirm request latency percentiles. Only complete successful payment workflows contribute to the end-to-end latency distribution. Warm-up activity is excluded from measured results.

This is a local orchestration benchmark. It does not measure external PSP latency, network-to-bank processing, webhook delivery latency, or production infrastructure capacity.

## 2. Prerequisites and start-up

- Go 1.25 or later.
- PayRail running locally.
- Use the same storage mode for all runs being compared.

For an in-memory baseline:

```bash
go run ./cmd/payrail
```

For PostgreSQL-backed measurements, use the Compose stack:

```bash
docker compose up --build
```

The Compose stack exposes the API at `http://127.0.0.1:8080`.

## 3. Run one benchmark

```bash
go run ./cmd/loadtest \
  -base-url http://127.0.0.1:8080 \
  -warmup 5s \
  -duration 30s \
  -concurrency 10 \
  -amount 49900 \
  -currency INR \
  -json benchmark-results.json
```

CLI defaults are: base URL `http://127.0.0.1:8080`, no warm-up, 15-second measurement, concurrency 8, amount 49,900 minor units, currency INR, and 10-second request timeout.

The invocation creates a random run ID and unique idempotency-key namespace. This prevents a later run against the same in-memory process from replaying cached responses from an earlier run. Every worker reuses its own PaymentMethod but creates new PaymentIntents.

Once a worker starts a create/confirm workflow, a bounded workflow context allows confirmation to finish even when the measurement deadline stops new workflows. The reported drain duration captures that work after the measurement timer expires. The measured phase timer begins only after every worker is ready at a start barrier.

## 4. Repeat a concurrency sweep

A single short run is useful for debugging, not for capacity conclusions. Prefer at least three independent repetitions at each concurrency level, each with a warm-up.

The automated E2E runner defaults to:

- warm-up: 3 seconds;
- measured duration: 10 seconds;
- repetitions: 3;
- concurrency: 1, 5 and 10.

It writes a JSON report for each warm-up and measurement, plus `benchmark-summary.json` and `benchmark-summary.csv`. Summary throughput and percentiles use medians across repetitions; the report also retains the observed P99 range.

When comparing builds, hold constant:

- Go version and compiler/toolchain;
- operating system and machine;
- in-memory versus PostgreSQL storage;
- database and Docker configuration;
- request amount, currency and capture mode;
- warm-up, measurement duration and concurrency values.

Do not compare the old five-second in-memory sweep with the newer PostgreSQL E2E sweep as though they were the same experiment. Their measurements answer different questions.

## 5. Run reliability tests

Basic checks:

```bash
make test
make test-race
make vet
```

Optional PostgreSQL repository tests require a disposable database and the PostgreSQL build tag:

```bash
PAYRAIL_TEST_DATABASE_URL='postgres://payrail:password@localhost:5432/payrail_test?sslmode=disable' \
  go test -tags postgres ./internal/store
```

The relevant concurrency tests exercise two independent service/repository instances, stale PaymentIntent revisions, reconciliation claims, refund completion races and retry backoff. Point integration tests only at a dedicated disposable database; they apply migrations and create their own records.

## 6. Run the full Windows E2E suite

```powershell
Set-ExecutionPolicy -Scope Process -ExecutionPolicy Bypass
.\scripts\Invoke-PayRailE2E.ps1
```

The runner creates uniquely named E2E and integration databases in the local Compose PostgreSQL container, performs Go checks, starts the PostgreSQL-enabled API and webhook receivers, runs payment/refund/ledger/webhook/failure-recovery scenarios, restarts PayRail against the same database, runs repeated load tests, and captures the final database/metrics state.

The result ZIP is written under `test-results/`. See [`../scripts/README.md`](../scripts/README.md) for runner options, database-safety behaviour and evidence-bundle contents.

## 7. Interpreting the numbers

Look at successful payments per second and tail latency together. If throughput plateaus while P95/P99 rises, the tested application or host may be approaching saturation. Use create/confirm percentiles to narrow down which request contributes to end-to-end latency.

Keep the following in mind:

- In-memory and PostgreSQL runs have different persistence costs.
- The API and load generator share a host in the supplied workflow and compete for CPU/memory.
- The processor is local and simulated; real processor round trips are not represented.
- Webhook delivery is asynchronous and is not included in payment API latency.
- Three short repetitions reduce one-run noise but do not produce a production SLO or a statistically rigorous capacity estimate.
- Host load, database state and Docker scheduling can affect local results.

The current recorded run is documented in [`benchmark-results.md`](benchmark-results.md). Treat it as a reproducible project snapshot, not a service-level guarantee.
