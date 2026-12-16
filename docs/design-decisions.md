# PayRail design decisions

This document records the important architectural choices made in the frozen implementation. Each entry states the context, decision and consequences.

## ADR-001 — Model the payment lifecycle with PaymentIntents and attempts

**Status:** Accepted

**Context.** A customer may need to retry a payment after a decline, and a single payment can pass through confirmation, additional action, authorization and capture.

**Decision.** Use a `PaymentIntent` as the durable aggregate for the overall payment lifecycle, and create a separate `PaymentAttempt` for each confirmation attempt.

**Consequences.** The PaymentIntent can return to `requires_payment_method` after a declined attempt while retaining the previous attempt record. Attempt-level processor references and failure reasons remain inspectable. The model also makes the difference between a payment's lifecycle and an individual authorization attempt explicit.

## ADR-002 — Put processor behavior behind an interface

**Status:** Accepted

**Context.** Payment business logic should not depend directly on a simulator implementation. The project also needs to model processor lookup and idempotent retries.

**Decision.** Define a `PaymentProcessor` interface with authorization, capture, refund and corresponding lookup operations. Supply a deterministic in-process simulator as the only implementation in this version.

**Consequences.** Service workflows can express the contract required from a processor without importing a provider SDK. Simulated scenarios and response-loss injection make failure paths repeatable. A real PSP adapter is a future extension, not part of this repository's current functionality.

## ADR-003 — Persist an operation before calling the processor

**Status:** Accepted

**Context.** If PayRail crashes after a processor accepts an operation but before PayRail persists the result, the local database cannot infer whether money moved.

**Decision.** Commit a `processing` PaymentIntent / pending refund reservation and a stable operation key before making the processor call. If the response is ambiguous, keep the operation unresolved and schedule reconciliation.

**Consequences.** An ambiguous timeout is not treated as a decline. The system can later look up the original operation or safely re-submit it with the same key. This relies on the processor's idempotency and lookup semantics; the simulator models the contract but does not provide durable provider records across process restarts.

## ADR-004 — Use a transactional outbox for domain events

**Status:** Accepted

**Context.** Updating a payment row and publishing a webhook are two separate actions. Publishing directly after a database commit can lose an event if the process crashes between the two actions.

**Decision.** Write the domain state change and corresponding outbox event in the same PostgreSQL transaction. A background worker later fans the event out to endpoint-specific delivery records.

**Consequences.** A committed state transition has a durable event to publish. The event is not delivered in the business transaction, so the API does not wait for merchant endpoints. The outbox does not make the remote HTTP request atomic with the local database.

## ADR-005 — Promise at-least-once webhook delivery, not exactly-once

**Status:** Accepted

**Context.** A receiver can accept a webhook and PayRail can crash before storing the 2xx acknowledgement. Retrying may therefore send the same event again.

**Decision.** Retry network errors and non-2xx responses with capped exponential backoff and jitter. After the configured attempt limit, move the delivery to a dead-letter state that can be replayed. Sign the exact payload with a timestamped HMAC-SHA256 signature.

**Consequences.** Consumers must verify signatures, enforce a timestamp tolerance, and deduplicate using the stable event ID. The example receiver demonstrates the pattern but stores deduplication state only in memory; it is not a production receiver implementation.

## ADR-006 — Make HTTP idempotency explicit and request-bound

**Status:** Accepted, with known recovery boundary

**Context.** Clients retry POST requests when a response is delayed or lost. A retry must not create a second resource or repeat a financial mutation.

**Decision.** Accept an optional `Idempotency-Key` header on POST requests. Scope a key by HTTP method and request URI, and bind it to a SHA-256 fingerprint of the request. Replays return the stored status/body with `Idempotency-Replayed: true`; an in-progress request or a mismatched body produces a conflict.

**Consequences.** Clients should reuse the same key only when retrying the same request. Keys are limited to 255 characters. In PostgreSQL mode the reservation is shared across processes and survives restart, but the payment mutation and cached HTTP response are not one atomic unit. A crash between those steps can leave an in-progress key that needs operational handling.

## ADR-007 — Use optimistic concurrency for PaymentIntent updates

**Status:** Accepted

**Context.** A process-local mutex cannot prevent two separate PayRail instances from concurrently mutating the same PaymentIntent.

**Decision.** Persist an internal `version` field. A repository update succeeds only if the row still has the version that the service originally read, and increments it on commit. The in-memory repository mirrors this rule.

**Consequences.** Stale writes are rejected as conflicts across independent PostgreSQL-backed service instances. The version is intentionally not part of the public JSON API. This avoids pretending that an in-process lock is a distributed concurrency mechanism.

## ADR-008 — Separate reconciliation eligibility from worker ownership

**Status:** Accepted

**Context.** A reconciliation worker must not race a processor call that is still executing in the request handler, and multiple workers must not process the same candidate simultaneously.

**Decision.** Store a `reconcile_after` timestamp and a separate owner/expiry lease. Fresh operations receive a 30-second grace period; ambiguous API outcomes become eligible immediately. Claims use `FOR UPDATE SKIP LOCKED` in PostgreSQL. Unresolved work uses persisted exponential backoff from 5 seconds up to 5 minutes.

**Consequences.** Eligibility controls *when* work may run; the lease controls *which worker* owns it. Expired leases permit recovery after worker failure. The two-minute lease is not renewed, so long-running handlers need to remain bounded or the lease protocol must be extended before production use.

## ADR-009 — Use an append-only double-entry ledger as the balance source

**Status:** Accepted

**Context.** Mutable balance counters can drift from the underlying history of captures, refunds and payouts.

**Decision.** Represent each financial movement as a journal with debit and credit postings. Validate that every journal balances and that postings target the expected accounts. Derive balances by aggregating ledger entries.

**Consequences.** Captures, refund reservations/completions, settlement and payout transitions are explainable as explicit accounting movements. Application interfaces insert journals but do not update or delete them. The model is educational and does not include all real-world accounting, tax, reserve, dispute or bank-reconciliation requirements.

## ADR-010 — Keep the financial domain explicitly simulated

**Status:** Accepted

**Context.** The goal is to study orchestration, reliability and accounting without requiring payment credentials, card data or real bank connections.

**Decision.** Use one demo merchant (`merch_demo`), simulated card PaymentMethods, an illustrative processing fee, immediate settlement and a manual `mark_paid` payout transition.

**Consequences.** Local experiments are deterministic and safe from real-money effects. There is no merchant authentication/authorization, tenant isolation, real card collection, real PSP, real settlement network or bank integration. The API must not be exposed as a public payment service.

## ADR-011 — Keep processor fault injection local and opt-in

**Status:** Accepted

**Context.** Reliability tests need to reproduce the case where the processor performs an operation but the response is lost.

**Decision.** Provide `POST /debug/faults` only when `PAYRAIL_ENABLE_FAULT_INJECTION=true`. Startup rejects the setting unless `HOST` resolves to a loopback address. The simulator can lose the next successful authorization, capture or refund response after recording the result.

**Consequences.** The failure mode is repeatable without an external network proxy. It is intentionally a local testing tool and must not be exposed on a network-accessible bind address.

## ADR-012 — Keep metrics labels bounded

**Status:** Accepted

**Context.** Per-payment or per-customer labels create unbounded time-series cardinality and can expose sensitive identifiers.

**Decision.** Export route patterns, methods, HTTP status codes and finite outcome labels. Do not use resource IDs, raw URL paths, customer data or payment amounts as labels.

**Consequences.** Metrics can describe request and worker behaviour without creating a new series for every payment. Detailed resource-level diagnosis remains in application logs and database records rather than Prometheus labels.

## Revisit before a real processor integration

The current decisions deliberately leave several contracts abstract. A real PSP integration would require a concrete review of provider idempotency retention, operation lookup semantics, asynchronous status updates, signature formats, API-versioning, timeouts, rate limits and provider-specific error classification. A production deployment would also require merchant authentication/authorization, tenant isolation, secret management, SSRF protections, durable consumer deduplication, lease renewal/monitoring, backup/recovery procedures and a security/compliance review.
