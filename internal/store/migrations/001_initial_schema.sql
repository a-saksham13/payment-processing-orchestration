CREATE TABLE IF NOT EXISTS payment_methods (
    id TEXT PRIMARY KEY,
    object TEXT NOT NULL,
    type TEXT NOT NULL CHECK (type = 'card'),
    customer_id TEXT NOT NULL,
    test_scenario TEXT NOT NULL CHECK (test_scenario IN ('success', 'decline', 'requires_action', 'ambiguous')),
    brand TEXT NOT NULL,
    last4 TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS payment_methods_customer_idx
    ON payment_methods (customer_id, created_at DESC);

CREATE TABLE IF NOT EXISTS payment_intents (
    id TEXT PRIMARY KEY,
    object TEXT NOT NULL,
    customer_id TEXT NOT NULL,
    payment_method_id TEXT,
    amount BIGINT NOT NULL CHECK (amount > 0),
    currency CHAR(3) NOT NULL,
    status TEXT NOT NULL CHECK (status IN (
        'requires_payment_method', 'requires_confirmation', 'requires_action',
        'processing', 'requires_capture', 'succeeded', 'canceled'
    )),
    capture_method TEXT NOT NULL CHECK (capture_method IN ('automatic', 'manual')),
    confirmation_method TEXT NOT NULL CHECK (confirmation_method IN ('automatic', 'manual')),
    amount_capturable BIGINT NOT NULL DEFAULT 0 CHECK (amount_capturable >= 0 AND amount_capturable <= amount),
    amount_received BIGINT NOT NULL DEFAULT 0 CHECK (amount_received >= 0 AND amount_received <= amount),
    last_payment_error JSONB,
    next_action JSONB,
    authorization_id TEXT,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    canceled_at TIMESTAMPTZ,
    authentication_done BOOLEAN NOT NULL DEFAULT FALSE,
    active_attempt_id TEXT
);

CREATE INDEX IF NOT EXISTS payment_intents_customer_idx
    ON payment_intents (customer_id, created_at DESC);
CREATE INDEX IF NOT EXISTS payment_intents_status_idx
    ON payment_intents (status, updated_at);

CREATE TABLE IF NOT EXISTS payment_attempts (
    id TEXT PRIMARY KEY,
    payment_intent_id TEXT NOT NULL REFERENCES payment_intents(id),
    payment_method_id TEXT NOT NULL REFERENCES payment_methods(id),
    attempt_number INTEGER NOT NULL CHECK (attempt_number > 0),
    status TEXT NOT NULL CHECK (status IN (
        'pending', 'requires_action', 'authenticated', 'authorized',
        'captured', 'declined', 'outcome_unknown'
    )),
    processor_reference TEXT,
    failure_code TEXT,
    failure_message TEXT,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    UNIQUE (payment_intent_id, attempt_number)
);

CREATE INDEX IF NOT EXISTS payment_attempts_intent_idx
    ON payment_attempts (payment_intent_id, attempt_number);

CREATE TABLE IF NOT EXISTS idempotency_records (
    scope TEXT NOT NULL CHECK (scope <> ''),
    idempotency_key TEXT NOT NULL CHECK (idempotency_key <> ''),
    request_hash TEXT NOT NULL,
    in_progress BOOLEAN NOT NULL DEFAULT TRUE,
    status_code INTEGER,
    content_type TEXT,
    response_body BYTEA,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (scope, idempotency_key)
);

CREATE INDEX IF NOT EXISTS idempotency_records_updated_idx
    ON idempotency_records (updated_at);

CREATE TABLE IF NOT EXISTS outbox_events (
    id TEXT PRIMARY KEY,
    event_type TEXT NOT NULL,
    aggregate_id TEXT NOT NULL,
    payload JSONB NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'processing', 'delivered')),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    available_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    locked_by TEXT,
    locked_until TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL,
    published_at TIMESTAMPTZ,
    last_error TEXT
);

CREATE INDEX IF NOT EXISTS outbox_events_pending_idx
    ON outbox_events (available_at, created_at)
    WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS outbox_events_lease_idx
    ON outbox_events (locked_until)
    WHERE status = 'processing';
