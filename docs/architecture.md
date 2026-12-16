# PayRail architecture

## Scope

This document describes the combined architecture built across implementations 01-13: the PaymentIntent API and lifecycle, simulated processor, PostgreSQL persistence, transactional outbox, signed webhook delivery, double-entry financial ledger, refunds, settlement, payouts, financial workflows, processor reconciliation, optimistic PaymentIntent concurrency, failure injection, metrics, and local load testing.


## Reliability and reconciliation

A background `ReconciliationRunner` invokes `ReconciliationService.ReconcileOnce` on a configurable interval. It claims eligible `processing` PaymentIntents and due `pending` refunds. Before an authorization or capture call, PaymentService commits the PaymentIntent as `processing`, stores the exact `PendingCaptureAmount` for captures, and sets `ReconcileAfter` to 30 seconds in the future. Before a refund processor call, FinancialService commits the refund reservation with the same 30-second grace period. These grace periods prevent ordinary in-flight API requests from being immediately raced by reconciliation. When either API processor call returns an ambiguous result, the API call has finished and the operation becomes immediately eligible for lookup. Subsequent failed recovery attempts use persisted exponential backoff starting at five seconds and capped at five minutes. Reconciliation first looks up the operation using its stable key. If no record exists, it re-submits the exact operation with the same idempotency key, covering a crash after the local pre-operation commit but before the request reached the processor. A missing lookup result is not treated as a definitive decline.

`SimulatedProcessor` now caches authorization, capture, and refund requests/results by stable operation key and exposes lookup methods. It supports controlled post-success response-loss injection for `authorize`, `capture`, and `refund`. The debug HTTP endpoint is registered only when `PAYRAIL_ENABLE_FAULT_INJECTION=true` and the server binds to a loopback host. The simulator cache is process-local, so the exercise covers a lost response while PayRail remains running, not recovery across process restart.

The `/metrics` endpoint exports Prometheus text metrics. `observability.Metrics` uses bounded labels (route pattern, method, status, and finite outcome names) and excludes resource IDs, raw URL paths, customer data, and payment amounts. API instrumentation wraps the HTTP handler; webhook workers record attempts, retries, dead letters, and errors; the reconciliation runner records runs and resolved/unresolved candidates.

Migration `004_reliability_indexes.sql` adds partial indexes for reconciliation candidate scans. Migration `005_pending_capture_recovery.sql` stores the exact pending capture amount so a partially captured payment can be safely retried after an interrupted operation. Migration `006_payment_intent_versions.sql` adds the optimistic-concurrency revision used by repository compare-and-swap updates. Migration `007_reconciliation_claims.sql` adds `reconcile_after`, claim owner/expiry fields and partial indexes for eligible payment work. Migration `008_reconciliation_failure_backoff.sql` persists payment retry counts. Migration `009_refund_reconciliation_claims.sql` adds refund eligibility timestamps, claim owner/expiry fields, failure counters and partial indexes.

PaymentIntent mutations now use optimistic concurrency control. Each object carries an internal `version`; PostgreSQL updates use `WHERE id = $id AND version = $expected`, increment the version on success, and return a conflict when the row has changed. The in-memory repository performs the equivalent comparison under its mutex. The former service-wide `PaymentService` mutex was removed because it only serialized goroutines inside one process and did not coordinate separate instances. Deterministic tests create two independent services that read the same revision and race to confirm or reconcile; one writer commits and the stale writer receives a conflict. Concurrent refund tests also verify that refund totals cannot exceed the captured amount.

The PostgreSQL reconciliation claim uses a CTE with `FOR UPDATE SKIP LOCKED` to claim due PaymentIntents and refunds and persist a worker ID plus expiry. A worker releases its claim after each pass; if it crashes, another instance can reclaim the row after expiry. The in-memory repository mirrors the claim contract under its mutex. Eligibility and ownership deliberately solve separate problems: `reconcile_after` prevents the worker from competing with a fresh API operation, while the lease prevents two reconciliation workers from owning the same operation. PaymentIntent version checks and idempotent refund finalization remain the final guards against stale/concurrent completion. Claims are not renewed, so unusually long-running reconciliation handlers should be bounded below the two-minute lease or gain lease renewal before deployment in a real PSP environment.

## Financial data flow

```text
PaymentIntent confirmed and authorized
    -> processor capture (stable operation idempotency key)
    -> PaymentIntent + PaymentAttempt + Capture + LedgerJournal + outbox event
       committed in one local database transaction

Refund requested
    -> lock PaymentIntent and merchant ledger accounts
    -> reserve refund amount (pending balance first, then available)
    -> create Refund(pending) + reservation journal + refund.created event
       committed together
    -> call simulated processor with stable refund ID as idempotency key
    -> on success: Refund(succeeded) + amount_refunded update
       + completion journal + refund.updated event committed together
    -> on ambiguous processor error: keep refund pending and funds reserved

Settlement batch
    -> lock pending/available ledger accounts
    -> move current positive merchant_pending balance to merchant_available
    -> mark the batch's capture records as settled
    -> persist batch + balanced journal together

Payout
    -> lock merchant_available and payout-in-transit accounts
    -> reserve available funds into merchant_payout_in_transit
    -> persist payout + journal together
    -> explicit local simulation marks payout paid
    -> move in-transit amount out and create payout.paid outbox event
```

## Domain model

- `Capture`: one final capture record per PaymentIntent in this version, including gross amount, fee, net amount, and optional settlement batch. It can be inspected at `GET /v1/payment_intents/{id}/capture`.
- `Refund`: one full or partial refund. `pending` means funds are reserved locally while the processor outcome is unresolved; `succeeded` means the simulated processor completed it.
- `LedgerJournalEntry`: an immutable journal containing balanced debit/credit lines.
- `Balance`: a projection of ledger postings, not an independently mutable balance counter.
- `SettlementBatch`: groups unsettled capture records and moves merchant funds from pending to available.
- `Payout`: reserves available funds and later records the simulated completion of the bank transfer.

## Ledger accounts and postings

All monetary values are integer minor units. The journal is the source of truth. Merchant credit-normal balances are derived as credits minus debits.

| Account | Owner | Normal side | Use |
|---|---|---|---|
| `processor_clearing` | `system` | Debit | Funds received/held in the simulated processor clearing account |
| `merchant_pending` | Merchant | Credit | Captured net funds awaiting settlement |
| `merchant_available` | Merchant | Credit | Funds eligible for payout |
| `processing_fee_revenue` | `system` | Credit | Simulated processing fee |
| `merchant_refund_payable` | Merchant | Credit | Merchant funds reserved for a pending refund |
| `merchant_payout_in_transit` | Merchant | Credit | Merchant funds reserved for an initiated payout |

Capture journal:

```text
Dr processor_clearing        gross capture
Cr merchant_pending           gross capture - fee
Cr processing_fee_revenue     fee
```

Refund reservation journal:

```text
Dr merchant_pending           amount allocated from pending
Dr merchant_available         remainder allocated from available
Cr merchant_refund_payable    total refund amount
```

Refund completion journal:

```text
Dr merchant_refund_payable    refund amount
Cr processor_clearing         refund amount
```

Settlement journal:

```text
Dr merchant_pending
Cr merchant_available
```

Payout initiation journal:

```text
Dr merchant_available
Cr merchant_payout_in_transit
```

Payout completion journal:

```text
Dr merchant_payout_in_transit
Cr processor_clearing
```

Every journal is validated for debit/credit balance and then checked by the repository against the exact accounts and amounts expected for that operation. A mathematically balanced journal posted to the wrong accounts is rejected. PostgreSQL stores journal headers, account rows, and posting rows. The repository exposes insert operations, not update/delete operations, for journal entries. Balances are calculated by aggregating postings.

## Processing fees

The default local simulator fee is 290 basis points (2.90%), configurable through `PROCESSING_FEE_BPS` from 0 to 10000. It is rounded half-up in minor units and is explicitly an educational assumption, not Stripe pricing or a real payment method's fee. The capture record stores gross, fee, and net amounts.

## Refund reservation and idempotency

A refund is reserved before calling the simulated processor. The repository transaction locks the PaymentIntent and merchant ledger accounts, checks that the amount does not exceed the captured amount remaining after successful and pending refunds, verifies the pending-balance allocation, increments `amount_refund_pending`, inserts a pending refund, posts the reservation journal, and inserts `refund.created`.

The processor request uses the stable refund ID as its idempotency key. The simulated processor caches the result and rejects key reuse with different parameters. On success, a second repository transaction moves the reserved amount out of refund payable, updates PaymentIntent refund totals, marks the Refund succeeded, posts the completion journal, and inserts `refund.updated`.

An error from the processor is treated as an unknown outcome rather than a definitive failure: the refund remains pending and its funds remain reserved. The reservation is initially ineligible for 30 seconds, so the reconciliation worker does not compete with the still-running API processor call. Once the API receives an ambiguous error, it marks the reservation immediately eligible. The worker claims due refunds with an expiring lease and persists exponential retry backoff when the processor lookup/replay is unsuccessful. If no authoritative processor result exists, the refund remains pending with funds reserved. Repository finalization is idempotent for the same processor reference: a concurrent second finalizer becomes a no-op and cannot insert another completion journal or outbox event; a different processor reference is rejected.

## Settlement and payout simulation

This project uses one demo merchant, `merch_demo`. A settlement batch immediately moves the current positive pending ledger balance to available. Its amount is based on the ledger balance after any refund reservations, rather than simply summing gross capture amounts. The repository locks merchant balance accounts and capture rows before committing the batch and journal. It also verifies that the pending-balance snapshot and complete unsettled-capture set have not changed since the service prepared the batch; stale snapshots are rejected and can be retried.

Payout creation locks the available and in-transit accounts and checks the requested amount against the ledger-derived available balance. It reserves funds by moving them into `merchant_payout_in_transit`. `POST /v1/payouts/{id}/mark_paid` is an explicit simulation operation; it does not contact a bank. Completion creates `payout.paid` in the outbox.

## API additions

- `GET /v1/payment_intents/{id}/capture`
- `POST /v1/refunds`
- `GET /v1/refunds/{id}`
- `GET /v1/payment_intents/{id}/refunds`
- `GET /v1/balance`
- `GET /v1/ledger/journals`
- `POST /v1/settlement_batches`
- `GET /v1/settlement_batches/{id}`
- `POST /v1/payouts`
- `GET /v1/payouts/{id}`
- `POST /v1/payouts/{id}/mark_paid`

All POST operations are wrapped by the existing API idempotency middleware. Refund and payout state changes also use stable operation IDs in the simulated processor where applicable.

## PostgreSQL schema additions

Migration `003_financial_core.sql` adds:

- Merchant ID and refund totals to `payment_intents`.
- `captures` and `refunds`.
- `ledger_accounts`, `ledger_journal_entries`, and `ledger_postings`.
- `settlement_batches` and `payouts`.
- Constraints on non-negative amounts, refund totals, balanced journal validation in the application, unique references, and capture/batch relationships.

The capture/payment state/event, refund reservation, refund completion, settlement, payout creation, and payout completion each persist their related records in database transactions.

## Optimistic PaymentIntent concurrency

`PaymentIntent.Version` is an internal revision token (`json:"-"`), not a public API field. New PaymentIntents start at version 1. A repository update includes the revision observed by the caller. PostgreSQL executes an update equivalent to:

```sql
UPDATE payment_intents
SET ..., version = version + 1
WHERE id = $1 AND version = $expected_version;
```

If no row is updated, the repository returns `ErrConflict`. The in-memory repository performs the same compare-and-swap check while holding its mutex. `PaymentService` no longer holds one process-wide mutex around all mutations: unrelated payments can progress concurrently, and separate application instances are coordinated by the shared database revision. The financial repository also increments the PaymentIntent version when refund totals change. Migration `006_payment_intent_versions.sql` adds the column.

Tests use two independent service instances sharing a repository, synchronized so both read the same revision before racing. They assert one winner, one stale-writer conflict, and one resulting capture/journal. An opt-in PostgreSQL integration test in `internal/store/postgres_concurrency_integration_test.go` exercises two independent repository pools and verifies both compare-and-swap rejection and transaction rollback. Run it against a disposable database with `PAYRAIL_TEST_DATABASE_URL=... go test -tags postgres ./internal/store`.

## Load testing

`cmd/loadtest` acts as an external merchant client. It creates one successful simulated card PaymentMethod per worker, then repeatedly creates and confirms PaymentIntents over HTTP. It reports complete payments/second, HTTP requests/second, end-to-end P50/P95/P99 latency, and failures. A unique cryptographic run ID scopes its idempotency keys, so repeated benchmark invocations do not replay records from earlier runs. The measured sweep and its limitations are documented in `docs/benchmark-results.md`; execution instructions are in `docs/benchmarking.md`.

## Current limitations

- The PostgreSQL migration and runtime paths have not been executed in this environment because Docker/PostgreSQL and outbound Go module downloads are unavailable. Run `docker compose up --build` locally to verify the pgx driver, migrations, optimistic version updates, and real transaction behaviour.
- The optional pgx driver is build-tagged (`postgres`). The starting project ZIP does not include `go.sum`; this environment could not reach the Go module proxy to generate it.
- The financial model has one demo merchant (`merch_demo`) and no merchant authentication/authorization. Do not expose these endpoints to untrusted callers.
- One final capture per PaymentIntent is supported. Multicapture is not implemented.
- Processing fees are illustrative, percentage-only, and configurable; they are not Stripe pricing.
- Settlement is immediate and manual. Payout completion is simulated; no bank or payment processor payout API is called.
- Refunds with ambiguous processor outcomes remain pending with funds reserved until the reconciliation worker finds an authoritative processor result.
- The simulated processor is idempotent and queryable for authorization, capture, and refund operation keys. Its records are process-local and do not survive simulator restart.
- The ledger does not yet model disputes, chargebacks, reserves, payout failures, taxes, negative-balance recovery, or bank-statement reconciliation.
- Payment and refund reconciliation use persisted eligibility, two-minute PostgreSQL worker leases, and bounded exponential retry backoff, but do not renew claims. The simulator remains process-local and production PSP idempotency/lookup semantics must be verified with a real adapter.
