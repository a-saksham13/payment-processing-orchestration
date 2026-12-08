# Implementation 06: Reliability engineering foundation

## Scope

This increment adds processor-operation lookup and reconciliation for ambiguous authorization, capture, and refund outcomes. It also adds controlled post-success response-loss injection and a Prometheus text metrics endpoint.

## Processor operation idempotency and lookup

`AuthorizationRequest` now carries an idempotency key. PayRail uses the stable PaymentAttempt ID as the authorization operation key. Capture continues to use `<payment_intent_id>/capture/1`, and refunds use the Refund ID.

`SimulatedProcessor` now caches authorization requests/results in addition to capture and refund requests/results. It exposes lookup methods that return both whether an operation exists and its authoritative result. For the `ambiguous` payment method scenario, the simulator records an authorization success but initially returns an unknown outcome. A later lookup recovers the authoritative authorization.

`InjectPostSuccessFailure(operation, count)` schedules one-shot failures after the simulated processor has stored a successful operation. Supported operations are `authorize`, `capture`, and `refund`. This reproduces the important failure case where the external side effect happened but the caller did not receive its response.

## Payment reconciliation

`PaymentService.authorize` now persists `processing` plus `outcome_unknown` when the processor call returns an error. It does not convert an ambiguous result into a decline. The stable attempt ID makes the external operation discoverable later.

`PaymentService.ReconcileProcessingIntent` distinguishes two cases:

- No local authorization ID: look up the authorization by active PaymentAttempt ID. If found, apply the same authorization transition logic as the normal request path. If not found, re-submit the same authorization with the same attempt ID as idempotency key. This handles a crash after the operation was durably marked processing but before the processor request was sent.
- Authorization ID already known: look up the stable capture operation key. If found, validate it against the saved capture amount. If not found, re-submit the capture using the persisted `PendingCaptureAmount` and the same capture key. On success, build the Capture and balanced ledger journal and persist the succeeded PaymentIntent, attempt, capture, journal, and outbox event together.

The normal and reconciliation flows share `applyAuthorizationResult`, avoiding two independent implementations of the authorization state machine. A recovered authorization is not counted as fully resolved if its automatic capture remains ambiguous; another reconciliation pass handles that capture.

## Refund reconciliation

`FinancialService.ReconcilePendingRefund` looks up a pending Refund using its stable Refund ID. If the simulated processor has an authoritative successful result, the existing completion flow writes the completion journal, marks the Refund succeeded, updates PaymentIntent refund totals, and creates `refund.updated` in one repository transaction. If no processor record exists, it loads the saved Capture to recover the processor capture reference and re-submits the refund with the same Refund ID as idempotency key. If that retry is still ambiguous, the funds remain reserved and the Refund stays pending.

## Reconciliation service and worker

`ReconciliationService.ReconcileOnce` scans a bounded set of processing PaymentIntents and pending Refunds through repository methods. It delegates state changes to PaymentService and FinancialService, and returns counts checked/resolved.

`ReconciliationRunner` runs independently from the webhook worker. Defaults are a five-second poll interval and batch size of 100, configurable with `RECONCILIATION_POLL_INTERVAL` and `RECONCILIATION_BATCH_SIZE`.

Migration `004_reliability_indexes.sql` adds partial indexes for processing PaymentIntent and pending Refund scans. Migration `005_pending_capture_recovery.sql` adds the bounded `pending_capture_amount` column so an uncertain partial capture can be retried with its exact original amount.

## Fault injection endpoint

`POST /debug/faults` accepts:

```json
{"operation":"capture","count":1}
```

The route is not registered by default. It is enabled only when `PAYRAIL_ENABLE_FAULT_INJECTION=true`, and startup refuses this configuration unless `HOST` is a loopback address. It is intended only for controlled local exercises.

## Metrics

`GET /metrics` exports Prometheus text format with:

- `payrail_http_requests_total` by method, ServeMux route pattern and status code.
- `payrail_webhook_delivery_attempts_total` by finite result category.
- Webhook delivery duration sum/count, retry count, and dead-letter count.
- Reconciliation run count and operations by kind/result.
- Background worker errors by worker kind.
- Scheduled processor fault injections by operation.

Labels intentionally exclude resource IDs, raw paths, customer data, and payment amounts.

## Important limitations

- The simulated processor's operation cache is process-local. This increment models a lost response while the PayRail process and simulator remain alive. It does not recover an operation after the simulator itself restarts. A real processor's durable idempotency/lookup API is the external source of truth.
- Reconciliation candidates are not yet claimed with a distributed database lease. Multiple PayRail instances can inspect the same candidate. Processor idempotency and repository uniqueness protect important side effects, but multi-instance coordination and state-transition locking need further work.
- The service-wide payment mutation mutex remains process-local. Database-level optimistic concurrency or row-locking for all payment mutations is future work.
- Metrics are in-process counters and reset when PayRail restarts. They are intentionally lightweight and dependency-free for this learning project. Reconciliation outcomes distinguish `resolved`, `unresolved` (no result yet), and `error` (lookup or retry failed).
- PostgreSQL integration execution remains unverified in this environment. The migration and PostgreSQL repository code are included, but a live PostgreSQL/Docker run is still required locally.


## Pre-operation persistence and crash-before-send recovery

A reconciliation worker must cover both sides of the network boundary: (1) the processor completed the operation but PayRail lost the response, and (2) PayRail committed its local operation record but crashed before the request reached the processor. To cover the second case, `PaymentService.authorize` now commits the PaymentIntent as `processing` and persists the stable PaymentAttempt ID before calling `Authorize`. Automatic and manual capture both go through `captureAuthorizedPayment`, which commits `processing` plus `PendingCaptureAmount` before calling `Capture`. Migration `005_pending_capture_recovery.sql` adds the non-negative, bounded `pending_capture_amount` column.

When a processor lookup returns no record, reconciliation re-submits the exact same operation with the same stable idempotency key. Authorization reuses the PaymentAttempt ID; capture reuses `<payment_intent_id>/capture/1` and the persisted amount; refund reuses the Refund ID and retrieves the processor capture reference from the saved Capture record. A provider must deduplicate requests by idempotency key for this retry to be safe. The simulator models that contract with process-local operation caches.

`applyAuthorizationResult` remains the single authorization transition function. A new `captureAuthorizedPayment` records the capture intent before the network call, and `completeCapturedPayment` is shared by normal and reconciliation paths so capture accounting and the `payment_intent.succeeded` outbox event are identical. Refund reconciliation similarly replays a missing operation and uses `completeRefund` for the final journal and state transition.

The lifecycle test expectations now include `payment_intent.processing` events, because PayRail durably enters the processing state before making an external request. Reconciliation metrics distinguish resolved, unresolved and failed candidates.
