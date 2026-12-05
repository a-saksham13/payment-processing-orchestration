# PayRail architecture: implementation 02

## Scope

This milestone adds HTTP idempotency-key handling to the in-memory Payments API. It does not yet add database durability, processor-side deduplication, or distributed coordination.

## Request path

```text
HTTP request
    -> common HTTP middleware (headers and content type)
    -> idempotency middleware (optional key reservation / replay)
    -> HTTP handler (parse and validate transport input)
    -> PaymentService (orchestrate business operation)
    -> Repository (load and save domain objects)
    -> PaymentProcessor interface (simulate external authorization/capture)
```

The idempotency middleware sits outside the route handlers so the same behaviour applies to all POST endpoints without duplicating it in every handler.

## Idempotency behaviour

1. A client optionally sends `Idempotency-Key` on a POST request.
2. PayRail scopes the key by HTTP method and request URI.
3. It hashes the exact request-body bytes and tries to reserve the `(scope, key)` pair.
4. A new key is marked in progress before the handler is called.
5. When the handler returns, PayRail stores the HTTP status, content type and response body.
6. A retry with the same key and fingerprint replays that first response and sets `Idempotency-Replayed: true`.
7. A retry with the same key but a different fingerprint returns `409 idempotency_key_reused`.
8. A concurrent retry while the first request is running returns `409 idempotency_key_in_use` and `Retry-After: 1`.

The first completed response is cached even when it is an error response. A request without an idempotency key follows the normal path and is not protected against duplicate submission.

## Why fingerprint the request?

A key identifies one logical mutation. If a caller accidentally reuses the same key for a different amount or payment method, replaying an unrelated response would be dangerous. The request fingerprint prevents that. This version fingerprints exact bytes, so clients should resend the same serialized JSON when retrying.

## Important distinction: API idempotency versus processor idempotency

This middleware prevents a client retry from executing the same HTTP mutation twice while the in-memory record exists. It does not solve the harder case where an external processor accepts an authorization or capture and PayRail crashes before recording the result.

A durable design will need:

- A database uniqueness constraint for `(scope, key)` and a persisted request fingerprint.
- A persisted operation state and response.
- A stable operation identifier propagated to the processor where supported.
- Reconciliation for processor outcomes that remain unknown.
- Transactions for local changes that must be committed together.

The in-memory implementation is a learning step, not a production guarantee. All records disappear on process restart, separate instances do not coordinate, and records do not currently expire.

## Main entities

- **PaymentMethod**: synthetic card instrument used by the simulator. `test_scenario` controls the deterministic processor response; it is a development-only field.
- **PaymentIntent**: long-lived record for one intended collection of funds.
- **PaymentAttempt**: one attempt to authorize the PaymentIntent. Retries create additional attempt records.
- **Idempotency record**: stores the request fingerprint and first HTTP response for one scoped key.

## Current lifecycle behaviour

- New PaymentIntent: `requires_payment_method`.
- Confirmation with a successful simulated method:
  - Automatic capture: authorize, capture, then `succeeded`.
  - Manual capture: authorize, then `requires_capture`.
- Declined attempt: attempt becomes `declined`; PaymentIntent returns to `requires_payment_method` and can be retried.
- Additional action: PaymentIntent becomes `requires_action`. `complete_action` simulates successful 3DS-style authentication.
  - Automatic confirmation continues authorization immediately.
  - Manual confirmation returns to `requires_confirmation`; the server confirms again.
- Ambiguous processor result: attempt becomes `outcome_unknown`; PaymentIntent remains `processing`. It is not represented as a decline or success.
- Manual capture: one capture operation completes the PaymentIntent. Partial capture is treated as final and releases the remainder in this simplified model.

## Concurrency and persistence limitations

The in-memory repository protects its maps with a mutex. The service serializes mutations with a single mutex to avoid state races in this first version. The idempotency reservation is also protected by the repository mutex, so concurrent requests in this process see the first reservation. This is intentionally conservative and limits throughput. Process restart loses all payment and idempotency state.

The next persistence milestone should move payment state and idempotency records into PostgreSQL transactions, introduce database-level uniqueness, and replace global serialization with row-level or optimistic concurrency control.

## Known limitations

- Simulated cards only; no real card data or network processing.
- Idempotency is in-memory, process-local, and has no expiry policy.
- Request fingerprints use exact request bytes rather than semantic JSON normalization.
- No database durability or multi-instance coordination.
- No processor-side idempotency key propagation.
- No authorization expiry scheduler.
- No processor reconciliation for ambiguous outcomes.
- No webhooks or transactional outbox.
- No double-entry ledger, refunds, disputes, settlement or payouts.
- No multicapture or asynchronous payment methods.

## Engineering decisions to revisit

1. What must be atomic when confirming a PaymentIntent?
2. How should a stable operation ID be used across a timeout and retry?
3. How can the system distinguish a known decline from an unknown processor outcome?
4. Which transitions should be enforced in the domain layer versus the service layer?
5. How should authorization expiry be represented and processed?
6. How should a durable idempotency record behave when a process crashes after the processor acts but before the HTTP response is stored?
