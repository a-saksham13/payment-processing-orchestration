# Implementation 09: Reconciliation and load-test reliability

This milestone fixes the concurrency-1 load-test failure from the previous E2E run and makes reconciliation work ownership explicit. It also improves benchmark workflow completion and E2E result classification.

## 1. Persisted reconciliation eligibility

**Files:** `internal/domain/payment.go`, `internal/service/payments.go`, `internal/store/postgres.go`, `internal/store/migrations/007_reconciliation_claims.sql`

`PaymentIntent` now has an internal `ReconcileAfter` timestamp. Before calling the processor, authorization and capture operations persist `processing` plus a timestamp 30 seconds in the future. This protects a normal in-flight API request from being picked up immediately by the reconciliation worker.

When an API processor call returns an ambiguous result, the request has completed its external call. The operation is therefore made immediately eligible for the first lookup. If a lookup or retry is still ambiguous during reconciliation, the next attempt is scheduled five seconds later. A transition to a non-processing state clears the timestamp.

A timestamp is preferable to checking `PaymentAttempt.Status == pending`: a process can crash after persisting the operation but before sending it to the processor. That pending attempt still needs to be recovered after the grace period.

Migration 007 adds `reconcile_after` and its partial candidate index, plus `reconciliation_locked_by` and `reconciliation_locked_until` columns.

## 2. Atomic reconciliation claims

**Files:** `internal/store/memory.go`, `internal/store/postgres.go`, `internal/service/reconciliation.go`

The repository contract now provides:

```go
ClaimProcessingPaymentIntents(workerID string, limit int, lease time.Duration, now time.Time)
ReleaseProcessingPaymentIntentClaim(paymentIntentID, workerID string)
```

PostgreSQL uses a CTE with `FOR UPDATE SKIP LOCKED` to select due, unleased rows and atomically assign the owner and expiry. The lease lasts two minutes. The in-memory implementation mirrors eligibility, owner checks and expiry under its repository mutex.

`ReconciliationService` creates a unique worker ID for each pass, claims a bounded batch, reconciles each item, and releases its claim. A stale worker cannot release a lease that has already expired and been assigned to another worker. If a process crashes, the lease expiry makes the item claimable again.

The timestamp and lease are separate safeguards:

- `reconcile_after` answers: *is the operation old enough to inspect?*
- the claim lease answers: *which worker currently owns the inspection?*

PaymentIntent optimistic version checks remain in place as the final protection against stale local writes.

## 3. Load-test workflow drain

**Files:** `cmd/loadtest/main.go`, `cmd/loadtest/main_test.go`

The measurement context now controls only whether a worker may start another payment. Each create/confirm pair receives its own bounded context with a deadline of twice the per-request timeout. If the measurement period ends after create begins, confirm is still attempted. Workers stop starting new pairs once the measurement context expires, then the benchmark waits for active pairs to finish.

The JSON report now separates:

- `actual_duration_seconds`: the measurement window used for throughput;
- `drain_duration_seconds`: the time spent finishing in-flight pairs after the measurement window;
- `total_elapsed_seconds`: the overall benchmark wall-clock duration.

A regression test cancels the measurement context while the create request is held in flight and verifies that the confirm request still completes.

## 4. E2E runner classification and outbox drain

**File:** `scripts/Invoke-PayRailE2E.ps1`

The runner no longer treats a non-zero load-test exit as proof that the JSON report is missing. It checks report existence/JSON validity independently from the benchmark's zero-failure status. A benchmark can therefore produce a valid diagnostic report and still correctly fail its zero-failure assertion.

After the benchmark sweep, the runner polls PostgreSQL for `pending` and `processing` outbox events for up to 90 seconds. It records the final count and fails the E2E check if the backlog does not reach zero before the API is stopped.

## 5. Tests and validation

Added tests cover in-memory eligibility, exclusive ownership, claim expiry/recovery, stale-owner release protection, and a reconciliation service skipping an operation before it becomes eligible. The PostgreSQL integration test now also exercises claims across two independent repository instances.

Validated in this build environment:

- `go test ./...`
- `go test -race ./...`
- `go vet ./...`
- default in-memory API and load-test builds

The PostgreSQL-tagged build and integration test could not be executed here: the source archive has no `go.sum`, and this environment cannot access `proxy.golang.org` to download pgx v5.7.2. Docker and PowerShell are also unavailable in this environment, so the Windows E2E runner and PostgreSQL migration must be exercised on the user's Windows/Docker setup. The runner is included in its updated form.

## 6. Current boundaries

The two-minute reconciliation lease is not renewed. Reconciliation handlers must finish within the lease; if production processor calls can exceed that bound, add lease renewal or a stricter processor deadline. The 30-second initial grace period is a safety window, not a proof that an API call cannot remain active longer. In a real provider adapter, the operation timeout and reconciliation grace should be configured together.

The simulated processor's operation records remain process-local. This implementation improves PayRail's local recovery coordination, but does not claim real PSP durability or production readiness.
