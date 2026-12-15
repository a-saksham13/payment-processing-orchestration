# Implementation 12: PostgreSQL timestamp typing and race-toolchain isolation

## 1. Explicitly type the PostgreSQL timestamp parameter

**File:** `internal/store/postgres.go`

`DeferProcessingPaymentIntentReconciliation` computes the next eligibility time by adding a PostgreSQL interval to the supplied retry timestamp. In the previous query, `$3` was untyped. PostgreSQL resolved the addition branch as an interval, while the `ELSE reconcile_after` branch was `timestamptz`, producing SQLSTATE `42804`.

The expression now explicitly casts the bound argument:

```sql
WHEN status=$4 THEN $3::timestamptz + make_interval(secs => LEAST(...))
ELSE reconcile_after
```

Both branches of the `CASE` now return `timestamptz`. The owner-checked update and retry-delay calculation are otherwise unchanged.

## 2. Strengthen persisted backoff integration coverage

**File:** `internal/store/postgres_concurrency_integration_test.go`

The PostgreSQL integration test still exercises all eight expected delays: 5, 10, 20, 40, 80, 160, 300, and 300 seconds. It now also reads `reconciliation_failures` directly from PostgreSQL at each step and verifies that the counter increments exactly once per deferral.

Each cycle checks the saved timestamp, verifies the payment cannot be claimed one millisecond early, and verifies it can be claimed at its due time. The test releases the final lease and fails if that release reports an error.

## 3. Add standalone C and Go/cgo/race probes

**File:** `scripts/Invoke-PayRailE2E.ps1`

Before running the full `go test -race ./...`, the runner now performs two small diagnostics when cgo is enabled:

1. It compiles and executes a minimal C program using the compiler configured by `go env CC`. This tests the compiler executable, linker, and ability to execute a generated native binary.
2. It runs a minimal Go program that imports `C` without `-race`, isolating the basic Go/cgo path.
3. It runs the same program with `go run -race`, isolating the cgo plus race-runtime build/link/run path independently of PayRail packages.

The results are written under `race-toolchain-probe/`. The runner also records the compiler target triple and search paths, alongside the Go environment and compiler version. A probe result is diagnostic information; it does not convert a failing full PayRail race test into a pass or skip. The only retained environment skip is the specifically recognised Windows ThreadSanitizer error 87.

## 4. Runner version and report updates

The PowerShell runner is version 1.7. Its normal and fallback JSON summaries both report the race-toolchain summary. Markdown output and the runner README list the new evidence files.

## 5. Validation

The code is formatted and the default Go unit tests, Linux race-enabled tests, `go vet`, and application builds are run for this package. The PostgreSQL-tagged integration test requires a running PostgreSQL database and the pgx module dependency; the PowerShell runner requires Windows and Docker. Those environment-specific checks are not represented as passed unless executed successfully.
