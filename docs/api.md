# PayRail HTTP API reference

This page documents the HTTP routes implemented by the frozen PayRail 14.1 codebase. It describes the local simulated system; it is not a Stripe API specification or a production payment API contract.

## 1. Conventions

### Base URL

The default local API address is:

```text
http://127.0.0.1:8080
```

The Docker Compose stack publishes the same API on `http://127.0.0.1:8080`. Set `HOST` and `PORT` to change the bind address and port.

### Request and response format

- All API responses are JSON except `GET /metrics`, which returns Prometheus text exposition format.
- Every `POST` request to the API must have `Content-Type: application/json`, including action requests with an empty JSON object (`{}`).
- Request bodies are limited to 1 MiB.
- The JSON decoder rejects unknown fields and trailing second JSON values.
- The API has no authentication or authorization layer in this version.
- Resource identifiers shown below are illustrative. Use IDs returned by earlier responses.

### Amounts and currency

All amounts are signed 64-bit integer values in the currency's minor unit. For INR, `49900` represents ₹499.00. Currency is normalized to uppercase and must be a three-letter code. The simulator does not perform foreign-exchange conversion.

### Idempotency

Every `POST` endpoint accepts an optional `Idempotency-Key` header. It is strongly recommended for retriable mutations:

```http
Idempotency-Key: order-123-confirmation-1
```

The key is limited to 255 characters. PayRail scopes a key to the HTTP method and request URI and stores a SHA-256 fingerprint of the request. Repeating the same key with the same request replays the original status and response body and returns:

```http
Idempotency-Replayed: true
```

Reusing a key with a different request body returns `409 Conflict` with code `idempotency_key_reused`. A concurrent request while the first request is still executing returns `409 Conflict` with code `idempotency_key_in_use` and `Retry-After: 1`.

The header is optional in this implementation. Without it, a repeated POST executes as a new request. PostgreSQL mode persists idempotency reservations, but the operation and final cached HTTP response are not one atomic database unit; see [ADR-006](design-decisions.md#adr-006--make-http-idempotency-explicit-and-request-bound).

### Common error shape

Errors use the following envelope:

```json
{
  "error": {
    "code": "invalid_state",
    "message": "cannot confirm a payment intent in status \"succeeded\""
  }
}
```

Common status codes:

| HTTP status | Meaning | Typical codes |
|---:|---|---|
| `400` | Invalid JSON, invalid field value or invalid request | `invalid_json`, `invalid_request`, `invalid_idempotency_key` |
| `404` | Requested resource does not exist | `not_found` |
| `409` | State conflict, concurrent idempotency request or reused key | `invalid_state`, `idempotency_key_in_use`, `idempotency_key_reused` |
| `413` | Request body exceeds 1 MiB | `request_too_large` |
| `415` | POST request is not `application/json` | `unsupported_media_type` |
| `500` | Unexpected internal/persistence error | `internal_error`, `idempotency_store_error` |

A service validation error normally uses `400 invalid_request`; a resource lookup failure uses `404 not_found`; and a valid operation attempted in the wrong lifecycle state uses `409 invalid_state`. Internal database details are logged and are not returned in API error messages.

## 2. PaymentMethods

PaymentMethods are simulated card instruments attached to a customer. The only supported method type is `card`.

### `POST /v1/payment_methods`

Create a simulated PaymentMethod.

Request:

```http
POST /v1/payment_methods
Content-Type: application/json
Idempotency-Key: demo-payment-method-1

{
  "customer_id": "cus_demo",
  "type": "card",
  "test_scenario": "success"
}
```

| Field | Required | Description |
|---|---|---|
| `customer_id` | Yes | Customer to which the PaymentMethod belongs |
| `type` | No | Only `card` is supported; defaults to `card` |
| `test_scenario` | No | `success`, `decline`, `requires_action`, or `ambiguous`; defaults to `success` |

Response: `201 Created`

```json
{
  "id": "pm_example",
  "object": "payment_method",
  "type": "card",
  "customer_id": "cus_demo",
  "test_scenario": "success",
  "brand": "visa",
  "last4": "4242",
  "created_at": "2026-12-16T09:30:00Z"
}
```

Scenario behaviour:

| `test_scenario` | Simulated result |
|---|---|
| `success` | Authorization succeeds |
| `decline` | Authorization is declined with `card_declined` |
| `requires_action` | Confirmation requires the simulated `complete_action` step |
| `ambiguous` | The processor records authorization success but the API response is made ambiguous so reconciliation can recover it |

These are deterministic test scenarios, not real card-network outcomes.

### `GET /v1/payment_methods/{id}`

Retrieve a PaymentMethod. Returns `200 OK` with the same object shape as creation, or `404 not_found` if it does not exist.

## 3. PaymentIntents and attempts

A PaymentIntent represents the payment lifecycle. Each confirmation creates or resumes a separate PaymentAttempt. The main status values are:

| Status | Meaning |
|---|---|
| `requires_payment_method` | Waiting for a PaymentMethod; also the retryable state after a decline |
| `requires_confirmation` | Manual confirmation is required after the simulated customer action |
| `requires_action` | Additional simulated authentication is required |
| `processing` | Authorization/capture is in progress or its outcome is being reconciled |
| `requires_capture` | Authorized in manual capture mode; waiting for capture |
| `succeeded` | Capture completed successfully |
| `canceled` | PaymentIntent canceled before capture |

### `POST /v1/payment_intents`

Create a PaymentIntent.

Request:

```http
POST /v1/payment_intents
Content-Type: application/json
Idempotency-Key: order-123-payment-creation

{
  "amount": 49900,
  "currency": "INR",
  "customer_id": "cus_demo",
  "capture_method": "automatic",
  "confirmation_method": "automatic"
}
```

| Field | Required | Description |
|---|---|---|
| `amount` | Yes | Positive amount in minor units |
| `currency` | Yes | Three-letter currency code; normalized to uppercase |
| `customer_id` | Yes | Customer identifier |
| `capture_method` | No | `automatic` (default) or `manual` |
| `confirmation_method` | No | `automatic` (default) or `manual` |

The merchant ID is set internally to `merch_demo` in this version.

Response: `201 Created`

```json
{
  "id": "pi_example",
  "object": "payment_intent",
  "customer_id": "cus_demo",
  "merchant_id": "merch_demo",
  "amount": 49900,
  "currency": "INR",
  "status": "requires_payment_method",
  "capture_method": "automatic",
  "confirmation_method": "automatic",
  "amount_capturable": 0,
  "amount_received": 0,
  "amount_refunded": 0,
  "amount_refund_pending": 0,
  "created_at": "2026-12-16T09:31:00Z",
  "updated_at": "2026-12-16T09:31:00Z"
}
```

Fields with zero values are included. Optional values such as `payment_method_id`, `last_payment_error`, `next_action`, `authorization_id` and `canceled_at` appear only when applicable. Internal concurrency and reconciliation fields are not exposed.

### `GET /v1/payment_intents/{id}`

Retrieve the current PaymentIntent. Returns `200 OK` with the PaymentIntent shape above.

### `POST /v1/payment_intents/{id}/confirm`

Confirm a PaymentIntent using a PaymentMethod belonging to the same customer.

Request:

```http
POST /v1/payment_intents/pi_example/confirm
Content-Type: application/json
Idempotency-Key: order-123-confirmation-1

{
  "payment_method_id": "pm_example"
}
```

Response: `200 OK`. For a successful automatic-capture PaymentMethod, the PaymentIntent is returned with status `succeeded`:

```json
{
  "id": "pi_example",
  "object": "payment_intent",
  "customer_id": "cus_demo",
  "merchant_id": "merch_demo",
  "payment_method_id": "pm_example",
  "amount": 49900,
  "currency": "INR",
  "status": "succeeded",
  "capture_method": "automatic",
  "confirmation_method": "automatic",
  "amount_capturable": 0,
  "amount_received": 49900,
  "amount_refunded": 0,
  "amount_refund_pending": 0,
  "authorization_id": "auth_example",
  "created_at": "2026-12-16T09:31:00Z",
  "updated_at": "2026-12-16T09:31:02Z"
}
```

Other results:

- A decline returns the PaymentIntent in `requires_payment_method`, with a `last_payment_error` object. The declined attempt remains in attempt history. A later confirmation can use a different PaymentMethod.
- An additional-action scenario returns `requires_action` and a `next_action` object such as `{"type":"simulated_3ds","description":"Complete the simulated card authentication to continue."}`.
- An ambiguous processor result returns a PaymentIntent in `processing`. It is not treated as a decline; the reconciliation worker will attempt to resolve it.
- Confirmation is allowed only in `requires_payment_method` or `requires_confirmation`. A PaymentMethod must belong to the PaymentIntent's customer.

### `POST /v1/payment_intents/{id}/complete_action`

Complete the simulated additional authentication step. Send `{}` as the body.

```http
POST /v1/payment_intents/pi_example/complete_action
Content-Type: application/json
Idempotency-Key: order-123-authentication-1

{}
```

Response: `200 OK` with the updated PaymentIntent. With automatic confirmation, PayRail proceeds to authorization. With manual confirmation, it moves to `requires_confirmation`, and the client must call `confirm` again.

### `POST /v1/payment_intents/{id}/capture`

Capture an authorized PaymentIntent in manual capture mode.

Request:

```http
POST /v1/payment_intents/pi_example/capture
Content-Type: application/json
Idempotency-Key: order-123-capture-1

{
  "amount_to_capture": 30000
}
```

`amount_to_capture` is optional in practice: `0` or an omitted value defaults to the full `amount_capturable`. A positive value cannot exceed the authorized capturable amount. This version supports one final capture; a partial capture releases the un-captured remainder in this simplified model.

Response: `200 OK` with a PaymentIntent in `succeeded` after capture.

### `POST /v1/payment_intents/{id}/cancel`

Cancel a PaymentIntent before capture. Send `{}`.

```http
POST /v1/payment_intents/pi_example/cancel
Content-Type: application/json
Idempotency-Key: order-123-cancel-1

{}
```

Response: `200 OK` with status `canceled`. Only eligible states can be canceled; succeeded or processing payments cannot be canceled by this endpoint.

### `GET /v1/payment_intents/{id}/attempts`

List attempts for a PaymentIntent.

Response: `200 OK`

```json
{
  "data": [
    {
      "id": "pat_example",
      "payment_intent_id": "pi_example",
      "payment_method_id": "pm_example",
      "attempt_number": 1,
      "status": "captured",
      "processor_reference": "proc_example",
      "created_at": "2026-12-16T09:31:01Z",
      "updated_at": "2026-12-16T09:31:02Z"
    }
  ]
}
```

Attempt status values include `pending`, `requires_action`, `authenticated`, `authorized`, `captured`, `declined` and `outcome_unknown`.

### `GET /v1/payment_intents/{id}/capture`

Retrieve the final capture record.

Response: `200 OK`

```json
{
  "id": "cap_example",
  "payment_intent_id": "pi_example",
  "merchant_id": "merch_demo",
  "processor_capture_id": "capture_example",
  "processor_reference": "proc_capture_example",
  "amount": 49900,
  "fee_amount": 1447,
  "net_amount": 48453,
  "currency": "INR",
  "captured_at": "2026-12-16T09:31:02Z"
}
```

`settlement_batch_id` is included after a settlement batch associates the capture with that batch.

## 4. Refunds

Only successfully captured PaymentIntents can be refunded. The refund amount cannot exceed the captured amount less successful and pending refunds.

### `POST /v1/refunds`

Create a full or partial refund.

Request:

```http
POST /v1/refunds
Content-Type: application/json
Idempotency-Key: order-123-refund-1

{
  "payment_intent_id": "pi_example",
  "amount": 10000,
  "reason": "requested_by_customer"
}
```

| Field | Required | Description |
|---|---|---|
| `payment_intent_id` | Yes | Successfully captured PaymentIntent |
| `amount` | No | Amount in minor units; `0` or omitted means the remaining refundable amount |
| `reason` | No | `requested_by_customer` (default), `duplicate` or `fraudulent` |

Response: normally `201 Created` when the simulated processor completes synchronously; `202 Accepted` when the refund remains `pending` because the processor outcome is ambiguous.

Example `201` response:

```json
{
  "id": "re_example",
  "payment_intent_id": "pi_example",
  "capture_id": "cap_example",
  "merchant_id": "merch_demo",
  "amount": 10000,
  "currency": "INR",
  "status": "succeeded",
  "reason": "requested_by_customer",
  "processor_reference": "proc_refund_example",
  "created_at": "2026-12-16T09:35:00Z",
  "updated_at": "2026-12-16T09:35:01Z"
}
```

The refund is reserved in the ledger before the processor call. A pending refund therefore has funds held in `merchant_refund_payable` until reconciliation confirms the processor outcome.

### `GET /v1/refunds/{id}`

Retrieve a refund. Returns `200 OK` with the Refund object shape shown above.

### `GET /v1/payment_intents/{id}/refunds`

List up to 100 refunds for a PaymentIntent.

Response: `200 OK`

```json
{
  "data": [
    {
      "id": "re_example",
      "payment_intent_id": "pi_example",
      "capture_id": "cap_example",
      "merchant_id": "merch_demo",
      "amount": 10000,
      "currency": "INR",
      "status": "succeeded",
      "reason": "requested_by_customer",
      "processor_reference": "proc_refund_example",
      "created_at": "2026-12-16T09:35:00Z",
      "updated_at": "2026-12-16T09:35:01Z"
    }
  ]
}
```

## 5. Balance, ledger, settlement and payouts

Financial endpoints default to merchant `merch_demo` and currency `INR` when those values are omitted. Amounts remain integer minor units.

### `GET /v1/balance`

Query parameters: `merchant_id` (optional) and `currency` (optional).

```http
GET /v1/balance?merchant_id=merch_demo&currency=INR
```

Response: `200 OK`

```json
{
  "merchant_id": "merch_demo",
  "currency": "INR",
  "pending": 48453,
  "available": 0,
  "refunds_pending": 0,
  "in_transit": 0
}
```

- `pending`: net captured funds awaiting settlement.
- `available`: funds moved through the settlement simulation and available for payout.
- `refunds_pending`: funds reserved for refunds not yet finalized.
- `in_transit`: funds reserved for payouts that have not been marked paid.

Balances are derived from ledger postings; they are not independent mutable counters.

### `GET /v1/ledger/journals`

Query parameters: `merchant_id` and `currency`, both optional. Returns up to 100 journal entries.

```http
GET /v1/ledger/journals?merchant_id=merch_demo&currency=INR
```

Response: `200 OK`

```json
{
  "data": [
    {
      "id": "je_example",
      "merchant_id": "merch_demo",
      "reference_type": "capture",
      "reference_id": "cap_example",
      "currency": "INR",
      "description": "Record successful payment capture",
      "lines": [
        {"account_code": "processor_clearing", "owner_id": "system", "debit": 49900, "credit": 0},
        {"account_code": "merchant_pending", "owner_id": "merch_demo", "debit": 0, "credit": 48453},
        {"account_code": "processing_fee_revenue", "owner_id": "system", "debit": 0, "credit": 1447}
      ],
      "created_at": "2026-12-16T09:31:02Z"
    }
  ]
}
```

Journal entries are append-only through application interfaces. Every journal must balance and must use the expected accounts for its business operation.

### `POST /v1/settlement_batches`

Move the merchant's current positive pending balance to available. Body fields `merchant_id` and `currency` are optional and default to `merch_demo` and `INR`.

Request:

```http
POST /v1/settlement_batches
Content-Type: application/json
Idempotency-Key: settlement-INR-1

{"merchant_id":"merch_demo","currency":"INR"}
```

Response: `201 Created`

```json
{
  "id": "sb_example",
  "merchant_id": "merch_demo",
  "currency": "INR",
  "amount": 48453,
  "capture_count": 1,
  "status": "completed",
  "created_at": "2026-12-16T09:40:00Z",
  "settled_at": "2026-12-16T09:40:00Z"
}
```

The simulation completes immediately. A request with no positive pending balance returns `409 invalid_state`.

### `GET /v1/settlement_batches/{id}`

Retrieve a settlement batch. Returns `200 OK` with the batch shape above.

### `POST /v1/payouts`

Reserve some or all of the merchant's available balance for payout.

Request:

```http
POST /v1/payouts
Content-Type: application/json
Idempotency-Key: payout-INR-1

{
  "merchant_id": "merch_demo",
  "currency": "INR",
  "amount": 10000,
  "destination": "bank_demo"
}
```

`amount` is optional; `0` or an omitted value means request the full positive available balance. A positive amount cannot exceed the available balance. `destination` is an illustrative identifier; it is not validated against or sent to a real bank.

Response: `201 Created`

```json
{
  "id": "po_example",
  "merchant_id": "merch_demo",
  "currency": "INR",
  "amount": 10000,
  "status": "pending",
  "destination": "bank_demo",
  "created_at": "2026-12-16T09:45:00Z"
}
```

Creating a payout moves the funds from `merchant_available` to `merchant_payout_in_transit`.

### `GET /v1/payouts/{id}`

Retrieve a payout. Returns `200 OK` with the Payout shape above.

### `POST /v1/payouts/{id}/mark_paid`

Complete the simulated payout. Send `{}`.

```http
POST /v1/payouts/po_example/mark_paid
Content-Type: application/json
Idempotency-Key: payout-INR-1-mark-paid

{}
```

Response: `200 OK`

```json
{
  "id": "po_example",
  "merchant_id": "merch_demo",
  "currency": "INR",
  "amount": 10000,
  "status": "paid",
  "destination": "bank_demo",
  "processor_reference": "bankref_example",
  "created_at": "2026-12-16T09:45:00Z",
  "paid_at": "2026-12-16T09:45:03Z"
}
```

This endpoint creates a simulated bank-transfer reference. It does not make a bank transfer. Only pending payouts can be marked paid.

## 6. Webhooks

Webhook delivery is asynchronous. A successful business transaction writes an outbox event in the same local database transaction; workers fan it out to subscribed endpoints and deliver it independently.

### Supported event types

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

### `POST /v1/webhook_endpoints`

Register an endpoint and the event types it subscribes to.

Request:

```http
POST /v1/webhook_endpoints
Content-Type: application/json
Idempotency-Key: local-webhook-endpoint-1

{
  "url": "http://127.0.0.1:9000/webhooks",
  "event_types": ["payment_intent.succeeded", "refund.updated"]
}
```

`url` must be an absolute HTTP(S) URL without user information or fragment. Plain HTTP is allowed only for `localhost` or a loopback IP for local development; other destinations must use HTTPS. At most 20 event types can be subscribed. If `event_types` is omitted or empty, the endpoint subscribes to `*` (all supported events).

Response: `201 Created`. The signing secret is returned **only when the endpoint is created**; store it securely.

```json
{
  "data": {
    "id": "we_example",
    "url": "http://127.0.0.1:9000/webhooks",
    "enabled": true,
    "event_types": ["payment_intent.succeeded", "refund.updated"],
    "created_at": "2026-12-16T09:50:00Z",
    "updated_at": "2026-12-16T09:50:00Z"
  },
  "signing_secret": "whsec_REPLACE_WITH_RETURNED_SECRET"
}
```

The `signing_secret` value is intentionally excluded from subsequent endpoint retrievals.

### `GET /v1/webhook_endpoints`

List configured endpoints.

Response: `200 OK`

```json
{"data":[{"id":"we_example","url":"http://127.0.0.1:9000/webhooks","enabled":true,"event_types":["payment_intent.succeeded"],"created_at":"2026-12-16T09:50:00Z","updated_at":"2026-12-16T09:50:00Z"}]}
```

### `GET /v1/webhook_endpoints/{id}`

Retrieve one endpoint. The signing secret is never included.

### `POST /v1/webhook_endpoints/{id}/enable` and `/disable`

Enable or disable future fan-out for an endpoint. Send `{}`.

Response: `200 OK`

```json
{"id":"we_example","enabled":false}
```

Disabling an endpoint does not delete its existing delivery history.

### `GET /v1/webhook_endpoints/{id}/deliveries`

List up to 100 deliveries for an endpoint.

Response: `200 OK`

```json
{
  "data": [
    {
      "id": "whd_example",
      "event_id": "evt_example",
      "endpoint_id": "we_example",
      "event_type": "payment_intent.succeeded",
      "status": "delivered",
      "attempts": 1,
      "replay_count": 0,
      "available_at": "2026-12-16T09:31:02Z",
      "last_http_status": 204,
      "created_at": "2026-12-16T09:31:02Z",
      "delivered_at": "2026-12-16T09:31:03Z"
    }
  ]
}
```

Delivery status values are `pending`, `processing`, `delivered` and `dead_letter`.

### `GET /v1/webhook_deliveries/{id}`

Retrieve one delivery with the same fields as a list item.

### `GET /v1/webhook_deliveries/{id}/attempts`

Retrieve immutable HTTP attempt history.

Response: `200 OK`

```json
{
  "data": [
    {
      "id": "wha_example",
      "delivery_id": "whd_example",
      "replay_count": 0,
      "attempt_number": 1,
      "http_status": 204,
      "response_body": "",
      "duration_ms": 12,
      "created_at": "2026-12-16T09:31:03Z"
    }
  ]
}
```

### `POST /v1/webhook_deliveries/{id}/replay`

Replay a delivery in `dead_letter` state. Send `{}`. Replay resets the current retry counter, increments `replay_count` and preserves prior attempt history.

Response: `202 Accepted` with `{"data": <delivery>}`. A delivery that is not dead-lettered cannot be replayed.

### Webhook request envelope and headers

PayRail sends an HTTP POST with the event envelope:

```json
{
  "id": "evt_example",
  "object": "event",
  "type": "payment_intent.succeeded",
  "created": 1797413462,
  "data": {
    "object": {
      "id": "pi_example",
      "object": "payment_intent",
      "status": "succeeded",
      "amount": 49900,
      "currency": "INR"
    }
  }
}
```

The headers include:

```http
PayRail-Event-Id: evt_example
PayRail-Delivery-Id: whd_example
PayRail-Signature: t=1797413462,v1=<hex_hmac_sha256>
```

The signature is HMAC-SHA256 over the UTF-8 timestamp, a period (`.`), and the exact raw body bytes, using the endpoint's signing secret. Verify the signature against the raw body before decoding JSON. Enforce a timestamp tolerance; the included receiver uses five minutes. Retries reuse the event body and ID but have a fresh timestamp and signature. Because delivery is at least once, consumers must durably deduplicate by event ID before applying a repeated business effect.

The included example receiver can be started with:

```bash
WEBHOOK_SIGNING_SECRET='whsec_REPLACE_WITH_RETURNED_SECRET' go run ./cmd/webhook-receiver
```

It listens on `127.0.0.1:9000` by default and keeps its processed-event set in memory only.

## 7. Health, metrics and local fault injection

### `GET /healthz`

Returns `200 OK` when the API handler is reachable:

```json
{"status":"ok","service":"payrail"}
```

This is a liveness-style response. It does not independently prove that every dependency or background worker is healthy.

### `GET /metrics`

Returns Prometheus text exposition data. Metrics cover HTTP requests, webhook delivery attempts/durations/retries/dead letters, reconciliation runs/outcomes, worker errors and scheduled fault injections. Labels are bounded and omit resource IDs, raw paths, customer information and payment amounts.

### `POST /debug/faults` (optional, loopback only)

This endpoint is registered only when `PAYRAIL_ENABLE_FAULT_INJECTION=true`. PayRail refuses to start with the flag enabled unless `HOST` is a loopback address. It is intentionally not wrapped by the API idempotency middleware.

Request:

```http
POST /debug/faults
Content-Type: application/json

{"operation":"capture","count":1}
```

`operation` must be `authorize`, `capture` or `refund`; `count` must be positive.

Response: `202 Accepted`

```json
{
  "status": "scheduled",
  "operation": "capture",
  "count": 1,
  "description": "the next successful processor operation(s) will lose their response after the simulated processor records success"
}
```

This is a controlled simulation of a lost processor response. Do not enable it on a network-accessible bind address.

## 8. Endpoint index

| Method | Path | Purpose |
|---|---|---|
| `GET` | `/healthz` | API health |
| `GET` | `/metrics` | Prometheus metrics |
| `POST` | `/v1/payment_methods` | Create simulated card PaymentMethod |
| `GET` | `/v1/payment_methods/{id}` | Retrieve PaymentMethod |
| `POST` | `/v1/payment_intents` | Create PaymentIntent |
| `GET` | `/v1/payment_intents/{id}` | Retrieve PaymentIntent |
| `POST` | `/v1/payment_intents/{id}/confirm` | Confirm PaymentIntent |
| `POST` | `/v1/payment_intents/{id}/complete_action` | Complete simulated authentication |
| `POST` | `/v1/payment_intents/{id}/capture` | Capture an authorized PaymentIntent |
| `POST` | `/v1/payment_intents/{id}/cancel` | Cancel an eligible PaymentIntent |
| `GET` | `/v1/payment_intents/{id}/attempts` | List PaymentAttempts |
| `GET` | `/v1/payment_intents/{id}/capture` | Retrieve final Capture |
| `POST` | `/v1/refunds` | Create full or partial refund |
| `GET` | `/v1/refunds/{id}` | Retrieve Refund |
| `GET` | `/v1/payment_intents/{id}/refunds` | List refunds for PaymentIntent |
| `GET` | `/v1/balance` | Retrieve ledger-derived merchant balances |
| `GET` | `/v1/ledger/journals` | List ledger journals |
| `POST` | `/v1/settlement_batches` | Simulate pending-to-available settlement |
| `GET` | `/v1/settlement_batches/{id}` | Retrieve settlement batch |
| `POST` | `/v1/payouts` | Reserve available balance for payout |
| `GET` | `/v1/payouts/{id}` | Retrieve payout |
| `POST` | `/v1/payouts/{id}/mark_paid` | Simulate payout completion |
| `POST` | `/v1/webhook_endpoints` | Create webhook endpoint |
| `GET` | `/v1/webhook_endpoints` | List webhook endpoints |
| `GET` | `/v1/webhook_endpoints/{id}` | Retrieve webhook endpoint |
| `POST` | `/v1/webhook_endpoints/{id}/enable` | Enable endpoint |
| `POST` | `/v1/webhook_endpoints/{id}/disable` | Disable endpoint |
| `GET` | `/v1/webhook_endpoints/{id}/deliveries` | List endpoint deliveries |
| `GET` | `/v1/webhook_deliveries/{id}` | Retrieve webhook delivery |
| `GET` | `/v1/webhook_deliveries/{id}/attempts` | List delivery attempts |
| `POST` | `/v1/webhook_deliveries/{id}/replay` | Replay dead-letter delivery |
| `POST` | `/debug/faults` | Schedule local simulator response-loss fault; optional |

For implementation details and state diagrams, see [architecture.md](architecture.md). For the reasoning behind idempotency, reconciliation, the outbox and ledger design, see [design-decisions.md](design-decisions.md).
