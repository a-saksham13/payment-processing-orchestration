# Implementation 11: PostgreSQL retry correctness and E2E harness reliability

This milestone follows the December 15 E2E run. Payment and benchmark behavior was clean: concurrency 1, 5, and 10 completed with zero failed payments; the outbox drained; and the ledger remained balanced. The remaining failures were a PostgreSQL retry SQL type error, a scalar-query assertion that compared `psql` table formatting instead of the returned count, and an opaque Windows cgo/race-build failure.

## 1. PostgreSQL reconciliation backoff expression

**File:** `internal/store/postgres.go`

`DeferProcessingPaymentIntentReconciliation` previously built the retry timestamp with a nested `CASE` expression that PostgreSQL rejected with SQLSTATE `42804` (`CASE types timestamp with time zone and interval cannot be matched`).

The retry interval is now calculated with `make_interval(secs => ...)` and a numeric exponential expression:

- failure count 0: 5 seconds
- failure count 1: 10 seconds
- failure count 2: 20 seconds
- failure count 3: 40 seconds
- failure count 4: 80 seconds
- failure count 5: 160 seconds
- failure count 6 or greater: 300 seconds

The outer `CASE` returns a timestamp in both branches. The update remains owner-checked and releases the current claim. It increments the persisted failure counter only while the PaymentIntent is still `processing`; if the operation has already moved to another state, it preserves the prior no-retry behavior and resets the failure count.

## 2. Broader PostgreSQL backoff integration coverage

**File:** `internal/store/postgres_concurrency_integration_test.go`

`TestPostgresReconciliationClaimsAreExclusive` now exercises the full persisted retry sequence rather than only the first 5-second delay. For each delay, the test verifies:

1. The database stores the expected next eligibility timestamp.
2. A worker cannot claim the operation one millisecond before it becomes eligible.
3. A worker can claim it at the due timestamp.
4. Deferring the claim schedules the next backoff interval.

Timestamps are truncated to PostgreSQL's microsecond precision so the equality assertion tests the stored value rather than nanosecond rounding differences.

## 3. Scalar PostgreSQL query parsing

**File:** `scripts/Invoke-PayRailE2E.ps1`

`Invoke-DbQuery` accepts a `-Scalar` switch. Scalar queries now run through `psql -A -t`, which suppresses column headings and row-count footers. The helper strips an optional UTF-8 BOM, validates that exactly an integer was returned, and returns a numeric value.

The unbalanced-journal and processing-PaymentIntent assertions use this path. The row-count and multi-query inspection outputs remain tabular so their labels and headers are preserved.

## 4. Race-detector toolchain diagnostics

**File:** `scripts/Invoke-PayRailE2E.ps1`

The runner now records `go env -json` for GOOS, GOARCH, CGO_ENABLED, CC, and GOROOT, plus the configured C compiler's version where it can be resolved. If `go test -race ./...` fails for a reason other than the specifically recognized Windows ThreadSanitizer shadow-memory error 87, it runs `go test -race -x ./...` and captures stdout and stderr in separate files.

An unexplained cgo failure remains a failed check. The runner does not reinterpret it as a successful race test or an environment skip.

## 5. Runner metadata and documentation

The script is now version 1.6 in its header and both summary-generation paths. The evidence-bundle documentation lists the new race toolchain and diagnostic files.

## 6. Validation in this build environment

Passed:

- `go test -count=1 ./...`
- `go test -race -count=1 ./...` (Linux)
- `go vet ./...`
- Builds for `cmd/payrail`, `cmd/loadtest`, and `cmd/webhook-receiver`

Not run successfully here:

- `go test -tags postgres -count=1 ./internal/store` could not start because this environment does not have the pgx module checksum cached and external module download is unavailable.
- The integration test and migration require a running PostgreSQL instance. Docker and `psql` are not installed in this build environment.
- The PowerShell 5.1 runner cannot be executed in this Linux environment. Its changes are packaged for execution on the user's Windows/Docker setup.

The next E2E run is expected to verify the SQL expression and expanded backoff schedule against PostgreSQL, while also confirming the processing-state scalar assertion is parsed as the numeric count `0`.
