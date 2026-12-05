# PayRail architecture: implementation 01

## Scope

This milestone establishes the payment domain and HTTP API before introducing a database, queue, webhook delivery, ledger, or a real processor adapter.

## Request path

```text
HTTP request
    -> HTTP handler (parse and validate transport input)
    -> PaymentService (orchestrate business operation)
    -> Repository (load and save domain objects)
    -> PaymentProcessor interface (simulate external authorization/capture)
```

The HTTP layer does not decide payment transitions. The service coordinates the operation, and the domain types define the allowed states and configuration values.

## Main entities

- **PaymentMethod**: synthetic card instrument used by the simulator. `test_scenario` controls the deterministic processor response; it is a development-only field.
- **PaymentIntent**: long-lived record for one intended collection of funds.
- **PaymentAttempt**: one attempt to authorize the PaymentIntent. Retries create additional attempt records.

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

The in-memory repository protects its maps with a mutex. The service serializes mutations with a single mutex to avoid state races in this first version. This is intentionally conservative and limits throughput. Process restart loses all state. The next persistence milestone should move state transitions into database transactions, introduce idempotency records, and replace global serialization with row-level or optimistic concurrency control.

## Known limitations

- Simulated cards only; no real card data or network processing.
- No durable idempotency key handling yet.
- No database durability or multi-instance coordination.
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
