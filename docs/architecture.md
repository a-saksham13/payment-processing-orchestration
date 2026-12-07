# PayRail architecture: implementation 04

## Scope

This milestone adds webhook endpoint registration, event fan-out, signed HTTP delivery, retry scheduling, dead-lettering, delivery history, and manual replay. It builds on the PostgreSQL transactional outbox from implementation 03.

## Runtime components

```text
Payment API
    -> PaymentService
    -> Repository transaction
       -> payment_intents / payment_attempts
       -> outbox_events

Webhook worker: fan-out loop
    -> claim outbox event lease
    -> find enabled subscribed endpoints
    -> transactionally create webhook_deliveries
    -> mark outbox event dispatched

Webhook worker: delivery loop
    -> claim delivery lease
    -> sign exact event payload
    -> HTTP POST destination
    -> record immutable attempt
       -> 2xx: delivered
       -> non-2xx/network failure: retry with backoff
       -> max attempts: dead_letter

Operator / merchant API
    -> inspect endpoints, deliveries, and attempts
    -> replay a dead-letter delivery
```

## Domain model

- `OutboxEvent` records a payment lifecycle event and its immutable payload snapshot.
- `WebhookEndpoint` records a destination URL, enabled state, event subscriptions, and signing secret.
- `WebhookDelivery` is one event-to-one-endpoint delivery lifecycle.
- `WebhookDeliveryAttempt` is an append-only record of one HTTP attempt.

One outbox event can create multiple webhook deliveries. Each endpoint has an independent retry lifecycle, so one failing destination does not block another destination from receiving the same event.

## Fan-out transaction

`FanOutOutboxEvent` verifies the outbox lease, inserts one delivery per selected endpoint using a deterministic delivery ID, and marks the outbox event `dispatched` in one transaction. If the transaction fails, neither the deliveries nor the outbox acknowledgement commit. The `dispatched` status means fan-out completed; it does not mean destinations have received their webhooks.

The unique constraint on `(event_id, endpoint_id)` is a second line of defence against duplicate fan-out. The deterministic delivery ID makes retries of the fan-out operation stable.

## Delivery worker and leases

The runner has two polling loops:

1. Fan-out loop: claims `outbox_events` and creates per-endpoint delivery rows.
2. Delivery loop: claims `webhook_deliveries` and sends HTTP requests concurrently up to the configured process-local limit.

PostgreSQL claims use `FOR UPDATE SKIP LOCKED`. A claim increments the attempt count and assigns `locked_by` and `locked_until`. An expired lease can be reclaimed after a worker crash. Acknowledgement and retry operations verify that the caller still owns an unexpired lease.

The lease duration should exceed the HTTP request timeout. The defaults use a 30-second lease and an 8-second request timeout.

## Retry and dead-letter behaviour

All non-2xx responses and transport errors are retryable in this learning implementation. Retry delay uses capped exponential backoff with 0.5x-1.5x jitter. After `WEBHOOK_MAX_ATTEMPTS`, a delivery moves to `dead_letter`.

Each attempt is recorded in `webhook_delivery_attempts`, including HTTP status, a response-body excerpt, error text, duration, replay cycle, and attempt number. Replay is permitted only from `dead_letter`; it resets the current attempt counter, increments `replay_count`, and preserves earlier attempt records.

## Signature protocol

The worker sends `PayRail-Signature: t=<unix>,v1=<hex>` and computes HMAC-SHA256 over:

```text
<unix_timestamp>.<exact_raw_request_body>
```

The `PayRail-Event-Id` and `PayRail-Delivery-Id` headers identify the stable event and the endpoint-specific delivery. Each retry uses the same payload and IDs but a fresh timestamp/signature. Receivers should verify the signature before decoding JSON, enforce a timestamp tolerance, and deduplicate by event ID.

The included `internal/webhook` package implements signing and verification. `cmd/webhook-receiver` is a local example receiver.

## Delivery semantics

This is **at-least-once delivery**, not exactly-once delivery. A destination can accept a request and PayRail can crash before persisting the 2xx acknowledgement. The delivery lease will expire, and a later worker may send the same event again. Consumers must make event handling idempotent.

The stable `event_id` is the logical event identity. The stable `delivery_id` identifies that event's delivery to one endpoint. A replay creates another delivery attempt cycle but does not create a new logical event.

## Security boundaries

- Webhook secrets are generated from cryptographic randomness and returned in the endpoint-creation response. Subsequent endpoint retrievals omit the secret.
- Secrets are stored in plaintext in this learning implementation. Production systems should encrypt them at rest or use a secret-management service.
- Plain HTTP is accepted only for localhost/loopback development URLs. Other endpoints must use HTTPS.
- Redirects are not followed, to avoid forwarding signed requests to a redirect target.
- The sample API has no merchant authentication/authorization and does not provide production-grade DNS/IP SSRF protections. Do not expose it to untrusted users or use it as a production payment service.

## PostgreSQL schema additions

Migration `002_webhooks.sql` adds:

- `webhook_endpoints`: endpoint URL, subscriptions, enabled state, secret.
- `webhook_deliveries`: per-endpoint delivery status, retry counters, and lease state.
- `webhook_delivery_attempts`: immutable HTTP attempt history.

It also changes the outbox status constraint to distinguish `dispatched` from the legacy `delivered` state.

## Current limitations

- PostgreSQL runtime integration has not been exercised in this environment because Docker/PostgreSQL and outbound Go module downloads are unavailable. Run `docker compose up --build` locally to validate migrations and driver wiring.
- The optional pgx driver is build-tagged (`postgres`) and must be downloaded on the machine building the PostgreSQL binary.
- Payment mutation serialization remains process-local; two app replicas can still race on the same PaymentIntent.
- Payment operation and cached HTTP idempotency response are not yet committed as one transaction; crash recovery for in-progress idempotency reservations is unfinished.
- Processor-side idempotency and ambiguous outcome reconciliation are not implemented.
- Secrets are not encrypted at rest, endpoint APIs are unauthenticated, and DNS-level SSRF controls are not production complete.
- Ledger, refunds, disputes, settlement, payouts, and multicapture are not implemented.
