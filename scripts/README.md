# PayRail automated end-to-end test runner

Run `Invoke-PayRailE2E.ps1` from the extracted project. The script is intended for Windows PowerShell 5.1 and PowerShell 7; PowerShell 7 is recommended.

```powershell
Set-ExecutionPolicy -Scope Process -ExecutionPolicy Bypass
.\scripts\Invoke-PayRailE2E.ps1
```

It performs the full local test workflow against PostgreSQL. Repository initialization uses a 10-second ping budget followed by a separate 60-second migration budget; the API startup context and the runner health-check deadline are longer so neither budget is truncated by an outer timeout. Migration failures identify the version, operation stage and elapsed time:

1. Runs `go mod tidy`, unit tests, race tests when cgo is enabled, vet, and the PostgreSQL repository integration test (unless `-SkipUnitTests` is supplied). A known Windows ThreadSanitizer shadow-memory allocation failure (error 87) is reported as an environment skip. Other race-test failures remain failures and trigger a diagnostic rerun with `go test -race -x ./...`. The runner also compiles/runs a standalone C program, a Go program that imports C without race detection, and the same Go/cgo program with `-race`. These separate C compiler, basic cgo, and race-runtime failures. Run race detection under Linux/WSL or CI when the local Windows toolchain cannot execute it. The PostgreSQL integration tests verify payment and refund claim exclusivity, lease expiry, idempotent refund finalization, and every persisted exponential-backoff interval. The E2E run also requires all refund reservations to resolve and fails if PayRail logs an unexpected reconciliation-pass error.
2. Starts the Compose PostgreSQL service and creates uniquely named E2E and integration-test databases.
3. Builds PayRail with the `postgres` tag, the signed webhook receiver, and the HTTP load-test client.
4. Starts PayRail on a dynamically selected loopback port with local fault injection enabled.
5. Exercises idempotency replay and key-reuse conflicts.
6. Exercises successful automatic payments, declines/retries, simulated 3DS, manual confirmation, partial capture, and cancellation.
7. Exercises refunds, balance derivation, settlement, payout, and ledger journal balancing.
8. Exercises valid/invalid webhook signatures, fan-out, retry, dead-letter, replay, and endpoint enable/disable.
9. Injects authorization, capture, and refund response-loss faults and waits for reconciliation.
10. Restarts PayRail against the same database and verifies persisted resources and cached idempotency responses. The simulated processor derives provider-side IDs from operation idempotency keys so restarted processes do not reuse existing capture IDs.
11. Disables webhook destinations during the API load-test sweep. For each concurrency level it runs a warm-up followed by multiple independent measurement repetitions. Warm-up work is excluded from measurements and uses a separate idempotency-key namespace. It independently validates every JSON report and zero-failure result, then writes raw per-run reports plus median/range summaries in JSON and CSV. The load-test reports separate setup, warm-up, measured work and drain time, and include separate create/confirm request latency percentiles. The runner then waits up to 90 seconds for the transactional outbox to drain. Scalar count assertions use `psql -t` and are parsed as integers, avoiding header/footer text being mistaken for a count. It also asserts that no PaymentIntents remain in `processing`, no refunds remain pending, and no reconciliation worker errors were logged. The final database snapshot includes payment and refund eligibility/backoff/lease metadata and recent processor capture IDs.

## Results

A timestamped folder and a single ZIP are written under `test-results/`:

```text
test-results/
  run-YYYYMMDD-HHMMSS-fff/
  PayRail-E2E-Results-YYYYMMDD-HHMMSS-fff.zip
```

Upload the ZIP to the PayRail conversation for review. The transcript redacts the `signing_secret` returned when a webhook endpoint is created. Only synthetic IDs and test values are used.

## Options

```powershell
# Skip unit/race/vet and tagged PostgreSQL test commands
.\scripts\Invoke-PayRailE2E.ps1 -SkipUnitTests

# Skip the HTTP load-test sweep
.\scripts\Invoke-PayRailE2E.ps1 -SkipBenchmarks

# Warm-up + three 30-second repetitions, with custom concurrency levels
.\scripts\Invoke-PayRailE2E.ps1 -BenchmarkWarmupSeconds 5 -BenchmarkDurationSeconds 30 -BenchmarkRepetitions 3 -BenchmarkConcurrency 1,5,10,25

# Drop only the two unique test databases after capturing results
.\scripts\Invoke-PayRailE2E.ps1 -DropTestDatabases

# Stop the Compose PostgreSQL service at the end, retaining its volume
.\scripts\Invoke-PayRailE2E.ps1 -StopPostgresWhenDone
```

## Database safety

The runner starts `docker compose up -d postgres`. It does not run `docker compose down -v`. It creates uniquely named databases in that PostgreSQL container, so it does not use or erase the regular `payrail` database. By default, both test databases and the PostgreSQL container are left in place for inspection. `-DropTestDatabases` deletes only the two databases created by that run.

The local-only fault endpoint is enabled on a loopback-only PayRail bind. The script starts and stops its own PayRail and webhook receiver processes. It does not change the Compose volume or delete pre-existing PayRail data.

## Evidence bundle contents

- `summary.md`, `summary.json`: check outcomes and environment.
- `runner.log`: ordered test-run activity.
- `api-transcript.jsonl`: HTTP requests and responses; webhook signing secrets are redacted.
- `payrail-*.stdout.log`, `payrail-*.stderr.log`: PayRail application logs, including its restart.
- `webhook-receiver-*.stdout.log`, `webhook-receiver-*.stderr.log`: sample receiver logs.
- `go-*.log`: Go dependency, test, vet, integration-test, and build output. On a race-build failure, `go-test-race-trace.log` and its stderr counterpart preserve the verbose build trace; `go-race-toolchain.json`, `go-race-compiler*.txt`, and `race-toolchain-probe/` record compiler, cgo, and race-runtime diagnostics.
- `db-*.txt`: PostgreSQL query output and row-count snapshots.
- `metrics.txt`, `metrics-final.txt`: Prometheus metrics snapshots.
- `benchmarks/*.json`: raw warm-up and measurement reports for every concurrency/repetition pair, including setup, measurement, drain, component latency and end-to-end latency statistics.
- `benchmark-summary.json`, `benchmark-summary.csv`: per-concurrency medians across repetitions and observed P99 ranges.
- `outbox-backlog-final.txt`: final count of pending and processing outbox events after the drain window.

## Important limitations

- The PostgreSQL integration test is opt-in and requires the script-created disposable integration database.
- The simulator's processor-operation cache is in process memory. The script completes all fault-recovery tests before restarting PayRail; it does not claim cross-restart processor durability.
- The HTTP load test is a local simulator benchmark, not a statement of production capacity. All repetitions in one E2E sweep use the same PayRail process/database, but each invocation uses a distinct random run ID and idempotency-key namespace. Repeated medians reduce single-run noise; they do not establish confidence intervals or production capacity.
- The script uses the sample local Compose PostgreSQL credentials. Do not reuse them outside local development.
