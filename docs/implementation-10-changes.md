# Implementation 10: Capture persistence correctness and reconciliation backoff

This milestone addresses the concurrency-1 HTTP 409s observed when the E2E runner restarted PayRail before the load-test sweep. It also makes capture persistence failures diagnosable and prevents repeatedly retrying unresolved reconciliation records every poll interval.

## 1. Stable simulated processor identifiers

**File:** `internal/processor/processor.go`

The previous simulator generated provider-side IDs from a process-local atomic counter (`pcap_000001`, and so on). The E2E runner retains PostgreSQL data while restarting the API process, but a new simulator started its counter at zero. That could regenerate a `processor_capture_id` already protected by the unique index on `captures`.

Processor object IDs are now deterministic hashes of the operation kind and the operation's idempotency key. The same logical operation therefore reproduces the same authorization/capture/reference ID after a PayRail restart, while different operation keys produce distinct IDs. The in-memory lookup cache remains process-local; this change does not pretend to implement a real processor's durable storage.

Added tests verify stable IDs across newly constructed simulator instances and distinct capture IDs for different payment-intent operation keys.

## 2. Capture persistence diagnostics

**Files:** `internal/store/errors.go`, `internal/store/postgres.go`, `internal/store/postgres_financials.go`, `internal/service/errors.go`, `internal/httpapi/handler.go`

The capture transaction now wraps failures with a stage such as `validate_capture_record`, `update_payment_intent`, `save_attempt`, `insert_capture`, `insert_ledger_journal`, `insert_outbox_event`, or `commit_transaction`.

PostgreSQL unique-constraint violations retain their SQLSTATE and original driver diagnostic while preserving `errors.Is(err, store.ErrConflict)` behavior. For capture-related conflicts, the service maps a sanitized HTTP 409 to the client and logs the detailed internal cause on the server. The log can now distinguish a stale version, a duplicate capture constraint, and other persistence stages rather than collapsing them into one generic message.

## 3. Persisted reconciliation backoff

**Files:** `internal/store/migrations/008_reconciliation_failure_backoff.sql`, `internal/store/memory.go`, `internal/store/postgres.go`, `internal/service/reconciliation.go`

An unresolved result or reconciliation error is now deferred instead of immediately becoming eligible again. The backoff is 5, 10, 20, 40, 80, and 160 seconds, capped at 5 minutes. PostgreSQL persists the failure counter and next eligibility timestamp while releasing the worker claim. This is worker metadata and does not increment the PaymentIntent's optimistic business version.

The in-memory store mirrors the timing/ownership behavior for service tests. The failure counter is cleared when a PaymentIntent leaves processing or starts a new processing lifecycle.

## 4. E2E diagnostics and environment-aware race detector

**File:** `scripts/Invoke-PayRailE2E.ps1`

The runner now recognizes the specific Windows ThreadSanitizer shadow-memory allocation failure (`error code: 87`) as an environment skip, rather than reporting it as a code race. Other race-test failures remain failures. Users should still run race detection on Linux/WSL or CI.

After the benchmark and outbox drain, the runner checks that no PaymentIntent remains in `processing`. Its final inspection now captures active processing metadata, retry counts, lease ownership, and recent processor capture IDs.

## 5. Validation in this build environment

Validated:

- `go test ./...`
- `go test -race ./...` (Linux)
- `go vet ./...`
- `go build ./cmd/payrail`
- `go build ./cmd/loadtest`

The PostgreSQL-tagged integration test and migration 008 are included but require execution against the user's PostgreSQL container. The Windows PowerShell runner has been updated but cannot be executed in this Linux build environment.

## 6. Important boundaries

The simulated processor uses deterministic ID generation to make same-key retries reproducible across restarts, but its operation lookup cache is still process-local. A production processor adapter must rely on the provider's actual idempotency and operation lookup semantics. Reconciliation worker leases still have a fixed two-minute duration and are not renewed; long-running providers may require lease renewal.
