# Automated Windows end-to-end runner

`Invoke-PayRailE2E.ps1` automates the local PayRail verification workflow. It uses Docker Compose PostgreSQL, isolated databases, the PostgreSQL-enabled API build, the example webhook receiver and the HTTP load-test client.

PowerShell 7 is recommended; Windows PowerShell 5.1 is also supported.

## Run the full suite

Open PowerShell in the repository root:

```powershell
Set-ExecutionPolicy -Scope Process -ExecutionPolicy Bypass
.\scripts\Invoke-PayRailE2E.ps1
```

Or invoke PowerShell 7 explicitly:

```powershell
pwsh -NoProfile -ExecutionPolicy Bypass -File .\scripts\Invoke-PayRailE2E.ps1
```

The first run may download Go modules. Docker Desktop must be running, Docker Compose v2 must be available, and local TCP port 5432 must be free for the Compose PostgreSQL service.

## What the runner does

1. Checks Go, Docker and Compose prerequisites; runs `go mod tidy`.
2. Runs unit tests, race tests (with toolchain diagnostics), `go vet` and the PostgreSQL-tagged repository tests unless `-SkipUnitTests` is supplied.
3. Starts only the Compose `postgres` service and creates two uniquely named databases: one for the E2E scenario and one for PostgreSQL integration tests.
4. Builds the API with the `postgres` build tag, the webhook receiver and the load-test client.
5. Starts PayRail on a dynamically selected loopback port with local fault injection enabled, then waits for health.
6. Tests idempotency replay and rejection of key reuse with a different request body.
7. Tests successful automatic payments, declines and retries, simulated additional authentication, manual confirmation, partial capture and cancellation.
8. Tests webhook registration, signed delivery, retry, dead-lettering, replay and endpoint enable/disable.
9. Injects authorization, capture and refund response-loss faults and verifies reconciliation recovery.
10. Tests refund reservations, ledger balancing, settlement, payout and persistence/idempotency after an API restart.
11. Captures Prometheus metrics and database snapshots, disables webhook destinations during the load-test sweep, and runs a warm-up plus repeated measurements at configured concurrency levels.
12. Waits for the outbox to drain and verifies no PaymentIntents remain in `processing`, no refunds remain pending, no unbalanced journals exist and no unexpected reconciliation worker errors were logged.

PostgreSQL initialization has a 10-second connection-ping budget and a separate 60-second migration budget. The API startup context and runner health deadline are longer so the parent timeout does not truncate either stage. Migration diagnostics include the migration version, operation stage and elapsed time.

The Windows race preflight distinguishes C compiler, basic cgo and cgo/race runtime availability. A known ThreadSanitizer shadow-memory allocation failure (Windows error 87) is recorded as an environment skip; other race-test failures remain failures. Race testing should also run in Linux/WSL or CI.

## Options

```powershell
# Skip the Go test/race/vet and PostgreSQL-tagged test stage.
.\scripts\Invoke-PayRailE2E.ps1 -SkipUnitTests

# Skip the HTTP load-test sweep.
.\scripts\Invoke-PayRailE2E.ps1 -SkipBenchmarks

# Custom concurrency sweep, warm-up, duration and repetition count.
.\scripts\Invoke-PayRailE2E.ps1 `
  -BenchmarkWarmupSeconds 5 `
  -BenchmarkDurationSeconds 30 `
  -BenchmarkRepetitions 3 `
  -BenchmarkConcurrency 1,5,10,25

# Delete only the two uniquely named databases created by this run.
.\scripts\Invoke-PayRailE2E.ps1 -DropTestDatabases

# Stop the Compose PostgreSQL service after capturing results; keep its volume.
.\scripts\Invoke-PayRailE2E.ps1 -StopPostgresWhenDone
```

## Database and process safety

The runner starts `docker compose up -d postgres`. It does not run `docker compose down -v` and does not use or erase the regular `payrail` database. Each run creates uniquely named databases. By default, the test databases and PostgreSQL container are left in place for inspection.

`-DropTestDatabases` deletes only the two test databases created by that specific run. `-StopPostgresWhenDone` stops the Compose PostgreSQL service but retains the Docker volume. Review the script and database names before using cleanup options in a non-disposable environment.

The runner starts and stops its own PayRail and webhook receiver processes. Fault injection is enabled only on a loopback bind. The API transcript redacts the one-time webhook signing secret. The project uses synthetic IDs and test values.

## Evidence bundle

The runner writes a timestamped folder and a ZIP under `test-results/`:

```text
test-results/
  run-YYYYMMDD-HHMMSS-fff/
  PayRail-E2E-Results-YYYYMMDD-HHMMSS-fff.zip
```

The ZIP contains, where applicable:

- `summary.md` and `summary.json` — check results and environment metadata;
- `runner.log` — ordered runner activity;
- `api-transcript.jsonl` — API requests/responses with signing secrets redacted;
- PayRail and webhook receiver stdout/stderr logs;
- Go dependency, test, race, vet, integration-test and build logs;
- C/cgo/race toolchain probes and diagnostics;
- PostgreSQL query output and row-count snapshots;
- Prometheus metrics snapshots;
- raw warm-up and measurement JSON reports for each concurrency/repetition pair;
- `benchmark-summary.json` and `benchmark-summary.csv` with medians and P99 ranges;
- final outbox backlog counts.

Upload the ZIP when a run needs diagnosis. The individual `go-test.log`, `go-test-race.log` and related files contain the actual command output; the top-level terminal summary may only show the failure location and exit code.

## Interpretation limits

- The simulator's processor-operation cache is process-local. The runner performs response-loss recovery scenarios before restarting PayRail; it does not establish cross-restart processor durability.
- The load test measures the local simulator and the selected storage mode. It is not a production capacity claim.
- Multiple short repetitions and medians reduce single-run noise but do not create confidence intervals or service-level objectives.
- The sample Compose PostgreSQL credentials are for local development only.
