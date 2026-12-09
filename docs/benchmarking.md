# PayRail reliability and load testing

This guide describes the repeatable local benchmark included with PayRail. It measures a complete successful payment lifecycle over the HTTP API: create a PaymentIntent, then confirm it with a simulated successful card. Each worker creates one PaymentMethod before the measurement starts and reuses it for its own customer.

## Prerequisites

- Go 1.23 or newer.
- PayRail running locally. In-memory mode is sufficient for a quick code-path baseline.
- For persistence testing, use the PostgreSQL Compose setup and ensure the PostgreSQL build is available.

Start PayRail in one terminal:

```bash
go run ./cmd/payrail
```

The load test is deliberately a separate executable, so it behaves like an external merchant client rather than calling service methods directly.

## Run a benchmark

```bash
go run ./cmd/loadtest \
  -base-url http://127.0.0.1:8080 \
  -duration 30s \
  -concurrency 10 \
  -amount 49900 \
  -currency INR \
  -json benchmark-results.json
```

Or use the Makefile target:

```bash
BASE_URL=http://127.0.0.1:8080 DURATION=30s CONCURRENCY=10 REPORT=benchmark-results.json make loadtest
```

The tool reports:

- successful complete payments per second;
- API requests per second (create and confirm calls, including requests that fail);
- end-to-end create-plus-confirm payment latency P50, P95 and P99 (computed from fully successful payments only);
- minimum and maximum end-to-end latency for fully successful payments;
- failed payment operations and one representative error;
- the measured duration, drain duration, and total wall-clock duration separately.

Each invocation generates a cryptographically random run ID and includes it in customer identifiers and idempotency keys. Re-running the benchmark against the same in-memory API therefore does not replay a previous run's cached idempotency response. Once a worker starts a PaymentIntent create/confirm pair, it uses a separate bounded workflow context; the measurement deadline stops new workflows but does not cancel a workflow between creation and confirmation. Throughput uses the measurement window, while drain time reports how long in-flight pairs took to finish afterward.

The amount is expressed in the currency's minor unit. For INR, `49900` means ₹499.00. The benchmark uses the simulator's `success` scenario and automatic capture. It does not represent bank-network performance or a Stripe production environment.

## A useful concurrency sweep

Run the same duration and amount with different concurrency settings, for example 1, 5, 10, 25 and 50. Save each JSON report under a distinct name. Compare throughput and tail latency rather than throughput alone. If throughput stops increasing while P95/P99 latency rises, the application or host may be approaching saturation.

Keep the host, Go version, storage mode, database configuration and benchmark duration constant when comparing runs. Restart PayRail between short in-memory sweep runs if you want each result to start with a clean repository. Do not compare an in-memory run with a PostgreSQL run as though they were the same workload.

An initial local sweep is recorded in [`benchmark-results.md`](benchmark-results.md). It is deliberately labelled exploratory: it uses one short run per concurrency level, with the API and client sharing the same machine. Do not treat it as a capacity commitment.

## Reliability checks

Run the concurrency and race tests:

```bash
go test -race ./...
go test -count=25 ./internal/service ./internal/store ./internal/worker
```

The PaymentIntent versioning tests run two independent `PaymentService` instances against one shared repository. Both read the same PaymentIntent revision before either proceeds. Only one state mutation may commit; the stale writer receives a conflict. This is the compare-and-swap behaviour that PostgreSQL provides across application processes.

An optional PostgreSQL integration test uses two independent repository pools and verifies stale-write rejection plus transaction rollback:

```bash
PAYRAIL_TEST_DATABASE_URL='postgres://payrail:password@localhost:5432/payrail_test?sslmode=disable' \
  go test -tags postgres ./internal/store
```

Point this at a dedicated disposable database. The test applies migrations and creates/deletes its own test records. The tagged test requires the optional pgx module to be downloaded.

For PostgreSQL load testing, start the database and application, then run the same load-test command against the Compose API. Compare only runs with the same storage mode, host configuration and duration.

## Interpreting results

A benchmark report is a measurement of this machine and this specific PayRail build. It is not a universal throughput claim. In particular:

- The simulator is local and much faster than a real external payment processor.
- PaymentIntent writes use optimistic concurrency. The service passes the revision it read, and the repository updates only if that revision is still current. This protects mutations across independent PayRail instances; the old process-wide `PaymentService` mutex has been removed.
- The in-memory repository still uses its own mutex to protect Go maps. That mutex is a property of the in-memory data structure, not a multi-process lock.
- The benchmark does not include webhook delivery latency in the payment request latency. Webhooks run asynchronously.
- In-memory storage measures a different cost profile from PostgreSQL.
- Reconciliation candidates become eligible after their persisted `reconcile_after` time and are claimed by a worker lease in PostgreSQL. The in-memory implementation mirrors this under a mutex. The two-minute lease is not renewed, so reconciliation handlers must remain bounded; the real processor's idempotency and lookup contract remains essential.

Use measurements to identify bottlenecks and formulate the next experiment, not as a production capacity estimate.

## Automated end-to-end runner

The Windows PowerShell runner in `scripts/Invoke-PayRailE2E.ps1` validates the complete stack using disposable databases. It separates JSON report creation from the benchmark's zero-failure result, then waits up to 90 seconds for the transactional outbox's `pending` and `processing` counts to reach zero before taking the final snapshot. A non-empty backlog is an explicit failure, rather than being hidden by an immediate API shutdown.
