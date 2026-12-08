# Implementation 05: Core financial infrastructure

## Added

- Financial domain models: Capture, Refund, LedgerJournalEntry, Balance, SettlementBatch, and Payout.
- A FinancialRepository implemented by the in-memory and PostgreSQL repositories.
- Capture accounting integrated with automatic and manual capture.
- Configurable illustrative processing fee in basis points (`PROCESSING_FEE_BPS`, default 290).
- Processor-side idempotency for simulated capture and refund operations, including parameter-mismatch rejection.
- Two-stage refund workflow: reserve funds and persist `refund.created`, call processor, then finalize and persist `refund.updated`.
- Double-entry ledger postings and derived merchant balance views.
- Manual settlement batch operation moving pending funds to available.
- Payout reservation and simulated payout completion, including `payout.paid` outbox event.
- HTTP APIs for refunds, balance, ledger journals, settlement batches, and payouts.
- PostgreSQL migration `003_financial_core.sql`.
- Service, processor, and HTTP tests for financial flows and accounting invariants.
- Capture lookup API (`GET /v1/payment_intents/{id}/capture`) for inspecting gross, fee, net, and settlement metadata.
- Repository-level checks that validate exact ledger accounts and amounts for captures, refund reservation/completion, settlement, and payout journals; a balanced but misposted journal is rejected.
- Settlement snapshot validation and deterministic account-row locking to serialize capture, refund, settlement, and payout postings.
- Tests for partial manual capture, full refund fee treatment, unknown refund outcomes, and stale settlement snapshots.

## Important design decisions

- Captures, payment state, payment attempts, journal entries, and outbox events are committed together.
- Refund funds are reserved before calling the processor. Ambiguous processor errors leave the refund pending and funds reserved.
- The ledger is append-only through repository operations. Balance is computed from postings rather than updated as a counter.
- Settlement and payout repository operations lock the relevant ledger accounts before checking and moving balances.
- The application currently supports one demo merchant (`merch_demo`) and one final capture per PaymentIntent.
- The fee schedule is an educational configurable assumption, not Stripe pricing.
- Payout completion and settlement are simulated; neither operation sends real money.

## Verification performed

- `go test ./...`
- `go test -race ./...`
- `go vet ./...`
- Default in-memory build and API integration tests

PostgreSQL runtime verification remains outstanding in this environment because Docker/PostgreSQL and outbound Go module downloads are unavailable. The migration and pgx build must be exercised locally.
