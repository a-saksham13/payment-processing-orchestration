# Implementation 14: PostgreSQL startup and benchmark reliability

Implementation 14 addresses the remaining test-infrastructure and measurement issues seen in the December 16, 2026 E2E run.

## PostgreSQL initialization budgets

`OpenPostgresRepository` now treats connection validation and schema migration as separate operations with independent child contexts:

- `PostgresPingTimeout`: 10 seconds for `PingContext`.
- `PostgresMigrationTimeout`: 60 seconds for the complete ordered migration set.
- `PostgresInitializationTimeout`: 75 seconds for the caller's outer storage-startup context. The outer context must exceed the two sequential child budgets; otherwise it would silently cancel the migration context before its own deadline.

The constants are exported within the internal store package so the API process uses the same outer budget. `cmd/payrail` uses `store.PostgresInitializationTimeout`. The Windows E2E runner allows 90 seconds for the API to become healthy, leaving scheduling margin beyond the application's 75-second startup budget.

Migration errors identify the migration version and the stage that failed (transaction start, advisory lock, migration-history check, statement execution, history insertion, or commit), and include elapsed time. `OpenPostgresRepository` adds the overall migration budget and total elapsed time. This makes a timeout actionable without logging database credentials or connection strings.

The PostgreSQL integration tests use a 90-second parent context so the repository's 60-second migration budget is not truncated by their test deadline. A small non-database test ensures the exported outer budget remains longer than the sequential ping and migration budgets.

## Benchmark methodology

The external load-test client supports a warm-up phase and keeps these durations separate:

- setup: create one PaymentMethod per worker;
- warm-up: exercise the same create/confirm request shape but exclude its measurements;
- measurement: the configured window during which new payment workflows may start;
- drain: time required to finish workflows that began before the measurement deadline;
- total elapsed: setup, warm-up, measurement and drain combined.

The measurement context stops workers from starting new payments. Each started create/confirm pair has its own bounded context, so the measurement deadline cannot strand a PaymentIntent between creation and confirmation. Throughput is computed using the measurement window, not the total elapsed time.

The JSON report includes end-to-end PaymentIntent create-plus-confirm P50/P95/P99, plus separate create-request and confirmation-request P50/P95/P99. End-to-end payment latency is calculated only for completed successful workflows. Component request latency samples are retained for both successful and failed requests so error paths remain visible in diagnostics.

The E2E runner (v2.0) defaults to a three-second warm-up, three ten-second measurement repetitions, and concurrency levels 1, 5 and 10. Each warm-up is run separately and its outbox is drained before the corresponding measurement begins. Every measurement uses a distinct load-test run ID and idempotency-key namespace. Raw warm-up/measurement JSON is retained; the runner writes `benchmark-summary.json` and `benchmark-summary.csv` with per-concurrency medians and observed P99 minimum/maximum values.

Repeated medians reduce the influence of one anomalous short run, but they do not establish confidence intervals or production capacity. Keep storage mode, host configuration, Go version, concurrency, request amount, and duration consistent when comparing runs.

## Validation

Validated in the implementation environment:

- `go test -count=1 ./...`
- `go test -race -count=1 ./...` on Linux
- `go vet ./...`
- builds of `cmd/payrail`, `cmd/loadtest`, and `cmd/webhook-receiver`
- load-test unit coverage for warm-up/measurement namespace separation, component latency fields, throughput excluding drain, and in-flight workflow draining

The PostgreSQL-tagged tests and Windows PowerShell E2E runner require the user's Docker/PostgreSQL and Windows environment. They are included in the project but were not executed in the implementation environment.
