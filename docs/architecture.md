# PayRail architecture: implementation 05

## Scope

This milestone completes the learning project's core financial flow: durable capture records, a double-entry ledger, partial/full refunds, merchant balance views, settlement batches, and payout records. It builds on the PaymentIntent lifecycle and transactional webhook outbox from implementations 01-04.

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

An error from the processor is treated as an unknown outcome rather than a definitive failure: the refund remains pending and its funds remain reserved. A future reconciliation feature must resolve that state. The simulator does not currently have a processor-side refund failure scenario.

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

## Current limitations

- The PostgreSQL migration and runtime paths have not been executed in this environment because Docker/PostgreSQL and outbound Go module downloads are unavailable. Run `docker compose up --build` locally to verify the pgx driver, migration 003, and real transaction behaviour.
- The optional pgx driver is build-tagged (`postgres`). The starting project ZIP does not include `go.sum`; this environment could not reach the Go module proxy to generate it.
- The financial model has one demo merchant (`merch_demo`) and no merchant authentication/authorization. Do not expose these endpoints to untrusted callers.
- One final capture per PaymentIntent is supported. Multicapture is not implemented.
- Processing fees are illustrative, percentage-only, and configurable; they are not Stripe pricing.
- Settlement is immediate and manual. Payout completion is simulated; no bank or payment processor payout API is called.
- Refunds with ambiguous processor outcomes remain pending with funds reserved. Refund reconciliation is not implemented yet.
- The simulated processor is idempotent for capture and refund operation keys, but the external processor adapter/reconciliation architecture is not implemented.
- The ledger does not yet model disputes, chargebacks, reserves, payout failures, taxes, negative-balance recovery, or bank-statement reconciliation.
- Payment mutation serialization remains process-local; multi-instance PaymentIntent state races need database-level concurrency control in the reliability phase.
