# Implementation 04: Webhook delivery workers

## Delivered

- Added `WebhookEndpoint`, `WebhookDelivery`, `WebhookDeliveryJob`, and immutable `WebhookDeliveryAttempt` domain models.
- Added repository contracts for endpoint management, atomic outbox fan-out, delivery leases, acknowledgements, retries, attempt history, and dead-letter replay.
- Added in-memory repository support for deterministic unit and end-to-end tests.
- Added PostgreSQL migration `002_webhooks.sql` for endpoints, per-endpoint deliveries, and attempt history.
- Added PostgreSQL implementations using transactions and `FOR UPDATE SKIP LOCKED` for worker claims.
- Added endpoint creation/list/retrieve/enable/disable APIs.
- Added delivery inspection, attempt-history, and dead-letter replay APIs.
- Added cryptographically random endpoint secrets and timestamped HMAC-SHA256 request signatures.
- Added two worker loops: outbox fan-out and concurrent HTTP delivery.
- Added capped exponential backoff with jitter, bounded request timeout, response excerpts, and dead-lettering.
- Added a sample local receiver that verifies PayRail signatures.
- Added tests for signed delivery, retries, dead-lettering, replay, signature validation, URL rules, and secret redaction.

## Key design decisions

- Fan-out and delivery are separate stages. One event creates one delivery per subscribed endpoint.
- The outbox row is marked `dispatched` in the same transaction that creates delivery rows. This means fan-out is durable; it does not claim the webhook was received.
- Endpoint deliveries have independent states and retries.
- HTTP 2xx is considered success; all other status codes and network errors are retried.
- Delivery is at-least-once. A receiver must deduplicate by event ID.
- Dead-letter replay resets the current retry counter but preserves the full delivery-attempt history.
- Redirects are not followed.

## Verification performed

- `go test ./...`
- `go test -race ./...`
- `go vet ./...`
- `go build ./cmd/payrail`
- `go build ./cmd/webhook-receiver`

PostgreSQL runtime migration/integration tests were not run because Docker, PostgreSQL, and outbound Go module downloads were unavailable in the authoring environment.
