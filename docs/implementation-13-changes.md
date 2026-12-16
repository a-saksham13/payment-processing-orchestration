# Implementation 13: Refund reconciliation reliability

## Problem observed in the v12 E2E run

The refund API transaction first persisted a pending refund reservation, then called the simulated processor. The reconciliation worker scanned every pending refund without checking whether the API request was still using it. It could therefore attempt to reconcile/finalize a refund concurrently with the API request. The unique ledger-journal reference protected the financial history from duplicate posting, but one finalizer could receive `resource already exists` and generate an unnecessary reconciliation-pass error.

## Design

Refund reconciliation now uses the same separation of concerns as PaymentIntent recovery:

- **Eligibility** answers when a pending refund may be reconciled.
- **Lease ownership** answers which worker may process it.
- **Idempotent finalization** protects the financial transition if an API request and worker still overlap after the grace period.

### 1. Persisted refund eligibility

`Refund` now carries internal reconciliation metadata that is omitted from public JSON:

- `ReconcileAfter`
- `ReconciliationFailures`
- `ReconciliationLockedBy`
- `ReconciliationLockedUntil`

`FinancialService.CreateRefund` persists a 30-second grace period in the reservation before the processor call. This keeps a normal in-flight API operation out of the worker's candidate set. If the processor call returns an ambiguous error, the API operation has finished its processor attempt, so `MarkRefundReconciliationEligible` shortens the due time to now.

### 2. Atomic claims and expiring leases

The repository contract adds:

- `ClaimPendingRefunds`
- `ReleasePendingRefundClaim`
- `DeferPendingRefundReconciliation`
- `MarkRefundReconciliationEligible`

PostgreSQL claims due pending refunds with a CTE and `FOR UPDATE SKIP LOCKED`, then persists a worker ID and lease expiry. The in-memory repository mirrors the ownership rules under its mutex. Expired leases can be reclaimed after a worker crash; owner checks prevent a stale worker from releasing a replacement worker's lease.

Migration `009_refund_reconciliation_claims.sql` adds the eligibility timestamp, retry counter, lease owner/expiry fields and partial indexes. Existing pending refunds are backfilled from `updated_at + 30 seconds` so historical reservations remain recoverable.

### 3. Persisted retry backoff

Failed refund reconciliation attempts defer the next eligibility time using the bounded sequence 5, 10, 20, 40, 80, 160 and then 300 seconds. Failure count and next eligibility are stored in the refund row, not held only in worker memory. Deferral and lease release occur in one repository update.

### 4. Idempotent refund completion

`CompleteRefund` now treats a repeated completion with the same processor reference as a successful no-op. It does not append another `refund_succeeded` journal or `refund.updated` outbox event. A different processor reference remains a conflict. The PostgreSQL implementation checks under a row lock; the in-memory implementation performs the equivalent check while holding the repository mutex.

This is the final financial-state guard if the API and worker overlap despite the eligibility grace period. Eligibility/leases reduce races; idempotent completion makes the business transition safe to repeat.

### 5. Reconciliation orchestration

`ReconciliationService.ReconcileOnce` claims refunds instead of scanning all pending reservations. It releases claims after processing, schedules persisted backoff after an unsuccessful attempt, and treats a refund that the API completed concurrently as resolved when it observes the succeeded state.

## Tests added

- A blocking processor test pauses the API after the refund reservation is persisted and verifies that the worker cannot claim the refund during the API operation's grace period.
- Memory repository tests verify eligibility, exclusive ownership, lease expiry, stale-owner safety, retry backoff and eligibility marking.
- A PostgreSQL-tagged integration test uses two independent repository connections to verify eligibility, exclusive claims, lease expiry, all retry intervals, and idempotent finalization with exactly one completion journal and event.
- A repository/service test verifies that repeating completion with the same processor reference is a no-op and a different reference is rejected.

## E2E runner v1.9

The runner asserts that the outbox drains, no PaymentIntents remain in `processing`, no refunds remain pending, and no reconciliation worker pass errors were logged. Its final database inspection now includes refund eligibility, retry and lease metadata.

## Validation status

The default Go test suite, Linux race-enabled suite, `go vet`, and builds of the API, webhook receiver and load-test client pass in the implementation environment.

The PostgreSQL-tagged integration test is included but was not executed in this environment because the pgx dependency/checksum is not cached and outbound module downloads are unavailable. Run the supplied E2E runner on the Windows/Docker environment to validate migration 009 and the two-connection PostgreSQL integration test against a real database.
