# PayRail architecture

This document describes the frozen Implementation 14.1 system. It is an implementation map, not a production reference architecture.

## 1. System at a glance

PayRail separates HTTP transport, application workflows, processor interaction, persistence and asynchronous work. The API process also runs webhook and reconciliation workers. PostgreSQL is the shared durable repository when the `postgres` build tag and `DATABASE_URL` are configured; otherwise, an in-memory repository is used.

```mermaid
flowchart TB
    subgraph Process[PayRail process]
      API[HTTP API and middleware]
      SVC[Payment / webhook / financial services]
      PROC[Processor interface]
      SIM[Simulated processor]
      WH[Webhook fan-out and delivery workers]
      REC[Reconciliation worker]
      MET[Prometheus metrics]
      API --> SVC
      SVC <--> PROC
      PROC <--> SIM
      SVC --> MET
      WH --> MET
      REC --> MET
    end
    DB[(Repository\nIn-memory or PostgreSQL)]
    API <--> DB
    SVC <--> DB
    WH <--> DB
    REC <--> DB
    OUT[Merchant webhook receiver]
    WH -->|Signed HTTP POST| OUT
    MON[Prometheus scraper] -->|GET /metrics| MET
```

### Responsibilities

| Component | Responsibility |
|---|---|
| `cmd/payrail` | Loads configuration, selects storage mode, wires services/workers, starts the HTTP server and coordinates graceful shutdown |
| `internal/httpapi` | Declares routes, validates JSON, applies HTTP idempotency middleware and maps service errors to HTTP responses |
| `internal/service` | Coordinates payment state transitions, processor calls, accounting transactions, webhook configuration and reconciliation |
| `internal/processor` | Defines the processor contract and provides deterministic local outcomes and lookup methods |
| `internal/domain` | Defines PaymentIntents, attempts, financial records, events and validation rules |
| `internal/store` | Implements repository contracts, transactions, in-memory storage and PostgreSQL persistence/migrations |
| `internal/worker` | Fans out outbox events, delivers webhook requests and reconciles uncertain processor operations |
| `internal/webhook` | Creates and verifies timestamped HMAC-SHA256 signatures |
| `internal/observability` | Exposes bounded-cardinality Prometheus text metrics |
| `cmd/loadtest` | Acts as an HTTP client to measure complete create-and-confirm payment workflows |

## 2. Payment lifecycle

A PaymentIntent is the aggregate representing the customer's overall attempt to pay. Each confirmation attempt is represented separately by a PaymentAttempt. This lets a declined attempt be recorded while the PaymentIntent remains available for a retry with another PaymentMethod.

```mermaid
stateDiagram-v2
    [*] --> requires_payment_method
    requires_payment_method --> requires_action: confirm / action required
    requires_payment_method --> processing: confirm / authorization starts
    requires_payment_method --> requires_payment_method: decline / attempt recorded
    requires_action --> processing: complete_action (automatic confirmation)
    requires_action --> requires_confirmation: complete_action (manual confirmation)
    requires_confirmation --> processing: confirm
    processing --> requires_capture: authorized / manual capture
    processing --> succeeded: authorized + automatic capture
    processing --> processing: ambiguous outcome / reconciliation pending
    requires_capture --> processing: capture
    requires_capture --> canceled: cancel
    requires_confirmation --> canceled: cancel
    requires_action --> canceled: cancel
    requires_payment_method --> canceled: cancel
    succeeded --> [*]
    canceled --> [*]
```

`requires_action` is a simulated additional-authentication step, not a real 3-D Secure integration. In automatic capture mode, successful authorization is followed by capture. In manual capture mode, authorization produces `requires_capture`; a later capture request can capture the full or a smaller amount. This version supports one final capture per PaymentIntent.

### Typical automatic-capture sequence

```mermaid
sequenceDiagram
    autonumber
    participant M as Merchant client
    participant A as HTTP API
    participant S as Payment service
    participant R as Repository
    participant P as Simulated processor
    M->>A: POST /v1/payment_intents
    A->>S: CreatePaymentIntent
    S->>R: Save PaymentIntent + created event
    R-->>S: Commit
    A-->>M: 201 PaymentIntent
    M->>A: POST /{id}/confirm
    A->>S: Confirm
    S->>R: Save processing state + attempt
    R-->>S: Commit
    S->>P: Authorize (stable operation key)
    P-->>S: Authorized
    S->>R: Save succeeded + capture + balanced journal + outbox event
    R-->>S: Commit
    A-->>M: 200 succeeded PaymentIntent
```

The sequence intentionally has a local commit before the processor call and another local commit after the processor result. This makes an in-flight operation visible to recovery if the process fails between those steps.

## 3. Persistence boundaries

The repository abstraction has in-memory and PostgreSQL implementations. PostgreSQL migrations are under `internal/store/migrations/` and are applied on startup in PostgreSQL mode.

Important transactional boundaries:

- Creating a PaymentIntent and inserting `payment_intent.created` into the outbox happen in one transaction.
- PaymentIntent and PaymentAttempt state changes are committed with their corresponding outbox event when an event is emitted.
- A successful capture commits PaymentIntent, PaymentAttempt, Capture, ledger journal and `payment_intent.succeeded` event together.
- Reserving a refund commits the pending Refund, reservation journal, PaymentIntent refund-pending amount and `refund.created` event together before the processor refund call.
- Completing a refund commits its succeeded state, completion journal and `refund.updated` event together.
- Settlement and payout transitions commit their records and balanced journals together. A paid payout also writes `payout.paid` to the outbox.

The outbox closes the local dual-write gap between changing database state and recording the event that must eventually be published. It does not make the database transaction and the remote HTTP delivery atomic.

## 4. Transactional outbox and webhooks

The outbox and webhook delivery queue are separate stages. An outbox event is fanned out into one delivery per enabled endpoint subscribed to that event type. Each delivery then has its own retry lifecycle.

```mermaid
flowchart TD
    TX[Business transaction] -->|aggregate update + event insert| OB[(Outbox event)]
    OB --> CLAIM[Fan-out worker claims event]
    CLAIM --> MATCH[Find enabled matching endpoints]
    MATCH --> CREATE[Create one delivery per endpoint]
    CREATE --> QUEUE[(Webhook deliveries)]
    QUEUE --> D[Delivery worker claims delivery]
    D --> SIGN[Sign exact event body]
    SIGN --> SEND[HTTP POST]
    SEND -->|2xx| DONE[delivered]
    SEND -->|network error / non-2xx| RETRY[Retry with capped backoff + jitter]
    RETRY -->|attempt limit exhausted| DLQ[dead_letter]
    DLQ -->|manual replay| QUEUE
```

Key semantics:

- An outbox event marked `dispatched` has completed endpoint fan-out; that does not mean all endpoints have acknowledged delivery.
- A delivery is marked `delivered` after a 2xx response. Network failures and non-2xx responses are retried.
- Exhausted deliveries enter `dead_letter` and can be replayed manually. Replay retains previous attempt records.
- The delivery contract is **at least once**, not exactly once. A receiver can receive an event even if PayRail crashes before persisting the acknowledgement.
- Consumers should verify the signature and deduplicate on the stable event ID. The example receiver uses an in-memory deduplication map only; production consumers need durable deduplication in the same transaction as their business effect.

Supported event types are:

- `payment_intent.created`
- `payment_intent.requires_action`
- `payment_intent.payment_failed`
- `payment_intent.processing`
- `payment_intent.amount_capturable_updated`
- `payment_intent.succeeded`
- `payment_intent.canceled`
- `refund.created`
- `refund.updated`
- `payout.paid`

Webhook signatures use `PayRail-Signature: t=<unix_timestamp>,v1=<hex_hmac_sha256>`. The HMAC input is the timestamp, a period, and the exact raw request body bytes. Retries preserve the event body and event ID but generate a fresh timestamp/signature.

## 5. Reconciliation and uncertain processor outcomes

A processor timeout does not prove that the operation failed. The processor may have completed the authorization, capture or refund while the response was lost. PayRail keeps the local state unresolved and asks the processor adapter for the authoritative outcome later.

```mermaid
sequenceDiagram
    autonumber
    participant API as API service
    participant DB as Repository
    participant PSP as Processor adapter
    participant W as Reconciliation worker
    API->>DB: Persist processing/pending state + stable operation key
    API->>PSP: Authorize / capture / refund
    PSP->>PSP: Record successful operation
    PSP--xAPI: Response lost / ambiguous error
    API->>DB: Mark operation eligible now
    Note over DB,W: Fresh operations have a grace period; unresolved retries use persisted backoff.
    W->>DB: Claim eligible work with owner lease
    W->>PSP: Lookup by original operation key
    alt Operation found
      PSP-->>W: Authoritative result
      W->>DB: Apply result and finalize state/accounting/event
    else Operation not found
      PSP-->>W: Not found
      W->>PSP: Re-submit exact operation with same key
      PSP-->>W: Result or another ambiguous outcome
      W->>DB: Finalize or schedule retry with backoff
    end
```

Implementation details:

- A `processing` PaymentIntent or `pending` refund is persisted before the processor operation begins.
- A 30-second `reconcile_after` grace period prevents the worker from racing an ordinary in-flight API request. When the API call returns ambiguously, the operation is made immediately eligible.
- PostgreSQL workers claim candidates with `FOR UPDATE SKIP LOCKED` and owner/expiry leases. The default claim lease is two minutes; claims are released after a pass. The lease is not renewed during a long-running handler.
- Unresolved operations use persisted exponential retry backoff from 5 seconds to a 5-minute cap.
- Reconciliation looks up the original operation key first. If not found, it re-submits the exact operation using the same key. This depends on processor-side idempotency semantics.
- PaymentIntent writes use optimistic concurrency (`version` compare-and-swap). Refund completion is idempotent for the same processor reference, preventing duplicate journals and events when API and worker completion overlap.

The simulator's operation cache is process-local. The E2E runner exercises fault recovery before restarting PayRail; the system does not claim that the simulated processor's lookup records survive a restart.

## 6. Financial ledger and money movement

Amounts are stored as integer minor units. The demo merchant is `merch_demo`. The ledger journal is the source of truth; balances are calculated from its postings rather than maintained as mutable counters.

```mermaid
flowchart LR
    CAP[Successful capture] --> PEND[merchant_pending]
    CAP --> FEE[processing_fee_revenue]
    PEND -->|settlement batch| AVAIL[merchant_available]
    PEND -->|refund reservation| REF[merchant_refund_payable]
    AVAIL -->|refund reservation| REF
    REF -->|processor refund succeeds| CLR[processor_clearing]
    AVAIL -->|payout created| TRANSIT[merchant_payout_in_transit]
    TRANSIT -->|mark payout paid| CLR
```

### Ledger accounts

| Account code | Owner | Role |
|---|---|---|
| `processor_clearing` | `system` | Simulated processor funds held/paid out |
| `merchant_pending` | Merchant | Net capture proceeds awaiting settlement |
| `merchant_available` | Merchant | Funds available for payout |
| `processing_fee_revenue` | `system` | Illustrative processing fee |
| `merchant_refund_payable` | Merchant | Funds reserved for an unresolved refund |
| `merchant_payout_in_transit` | Merchant | Funds reserved for a pending payout |

For a successful INR 499.00 capture at the default 2.90% fee (`290` basis points):

| Posting | Debit | Credit |
|---|---:|---:|
| `processor_clearing` | 49,900 | - |
| `merchant_pending` | - | 48,453 |
| `processing_fee_revenue` | - | 1,447 |
| **Total** | **49,900** | **49,900** |

Refunds use a two-stage accounting model. The reservation journal removes funds from pending/available merchant balances and credits `merchant_refund_payable`. Only after processor success does the completion journal debit that payable and credit processor clearing. If the outcome is ambiguous, the reservation remains in place until reconciliation resolves it.

Settlement is a manual, immediate simulation that moves the current positive `merchant_pending` balance to `merchant_available`. Payout creation reserves available funds in `merchant_payout_in_transit`; `POST /v1/payouts/{id}/mark_paid` simulates the later bank-transfer completion. Neither operation talks to a real bank.

Every journal must balance debits and credits, and repository checks also validate that the postings match the expected accounts and amounts for that operation. The application exposes journal insertion, not journal update/delete operations.

## 7. Concurrency model

Two controls solve different problems:

1. **Optimistic concurrency on PaymentIntents.** A mutation writes only if the persisted `version` equals the revision it read. A stale writer receives a conflict. This coordinates independent PayRail services/processes when they share PostgreSQL.
2. **Leases for background work.** Outbox, delivery and reconciliation workers claim rows with an owner and expiry. PostgreSQL `FOR UPDATE SKIP LOCKED` allows separate workers to claim different rows without blocking on the same candidate.

The in-memory repository implements equivalent synchronization with mutexes for local tests, but it cannot coordinate multiple processes.

## 8. Observability and load testing

`GET /metrics` exports Prometheus text metrics for HTTP request counts by route/method/status, webhook attempt outcomes/durations, retries, dead letters, worker errors, reconciliation outcomes and fault injections. Labels are bounded: resource IDs, customer information, raw paths and payment amounts are not used as metric labels.

`cmd/loadtest` behaves like an external merchant client. It creates one PaymentMethod per worker and repeatedly creates and confirms automatic-capture PaymentIntents over HTTP. It reports setup, warm-up, measurement and drain separately, along with end-to-end and per-operation latency percentiles. It measures the local simulator and the selected storage mode, not production processor/network capacity.

See [the benchmarking guide](benchmarking.md) and [recorded results](benchmark-results.md).

## 9. Operational startup and configuration

- Default bind: `127.0.0.1:8080`.
- Default storage: in-memory. Set `DATABASE_URL` in a PostgreSQL-enabled binary to select PostgreSQL.
- Compose publishes PayRail and PostgreSQL on host loopback addresses.
- PostgreSQL startup uses a 10-second connection-ping budget and a separate 60-second migration budget, under a 75-second application startup context.
- The server uses bounded read-header, read, write and idle timeouts and performs graceful shutdown.
- `POST /debug/faults` is absent unless `PAYRAIL_ENABLE_FAULT_INJECTION=true`; when enabled, the application exits at startup if `HOST` is not loopback.

## 10. Known limitations

- Only the simulated card processor exists; no real PSP contract is exercised.
- The simulator's lookup cache is not durable across PayRail restarts.
- The application models one demo merchant and has no merchant authentication or tenant isolation.
- PostgreSQL idempotency reservations and final cached HTTP responses are not one atomic unit with every payment operation. A crash in the completion gap can leave a durable in-progress key requiring operational recovery.
- Reconciliation leases are not renewed; handlers must remain bounded below the lease duration.
- Webhook delivery is at least once, and the consumer must deduplicate.
- The sample webhook receiver's event-ID deduplication is process-local.
- Fee, settlement and payout behaviour are illustrative; no real bank or accounting integrations exist.
