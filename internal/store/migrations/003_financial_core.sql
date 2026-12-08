ALTER TABLE payment_intents
    ADD COLUMN IF NOT EXISTS merchant_id TEXT NOT NULL DEFAULT 'merch_demo';
ALTER TABLE payment_intents
    ADD COLUMN IF NOT EXISTS amount_refunded BIGINT NOT NULL DEFAULT 0 CHECK (amount_refunded >= 0);
ALTER TABLE payment_intents
    ADD COLUMN IF NOT EXISTS amount_refund_pending BIGINT NOT NULL DEFAULT 0 CHECK (amount_refund_pending >= 0);

CREATE TABLE IF NOT EXISTS settlement_batches (
    id TEXT PRIMARY KEY,
    merchant_id TEXT NOT NULL,
    currency CHAR(3) NOT NULL,
    amount BIGINT NOT NULL CHECK (amount > 0),
    capture_count INTEGER NOT NULL CHECK (capture_count > 0),
    status TEXT NOT NULL CHECK (status IN ('completed')),
    created_at TIMESTAMPTZ NOT NULL,
    settled_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS settlement_batches_merchant_idx
    ON settlement_batches (merchant_id, currency, created_at DESC);

CREATE TABLE IF NOT EXISTS captures (
    id TEXT PRIMARY KEY,
    payment_intent_id TEXT NOT NULL UNIQUE REFERENCES payment_intents(id),
    merchant_id TEXT NOT NULL,
    processor_capture_id TEXT NOT NULL UNIQUE,
    processor_reference TEXT,
    amount BIGINT NOT NULL CHECK (amount > 0),
    fee_amount BIGINT NOT NULL CHECK (fee_amount >= 0 AND fee_amount <= amount),
    net_amount BIGINT NOT NULL CHECK (net_amount >= 0 AND net_amount = amount - fee_amount),
    currency CHAR(3) NOT NULL,
    captured_at TIMESTAMPTZ NOT NULL,
    settlement_batch_id TEXT REFERENCES settlement_batches(id)
);
CREATE INDEX IF NOT EXISTS captures_unsettled_idx
    ON captures (merchant_id, currency, captured_at)
    WHERE settlement_batch_id IS NULL;

CREATE TABLE IF NOT EXISTS refunds (
    id TEXT PRIMARY KEY,
    payment_intent_id TEXT NOT NULL REFERENCES payment_intents(id),
    capture_id TEXT NOT NULL REFERENCES captures(id),
    merchant_id TEXT NOT NULL,
    amount BIGINT NOT NULL CHECK (amount > 0),
    currency CHAR(3) NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('pending', 'succeeded', 'failed')),
    reason TEXT,
    processor_reference TEXT,
    failure_code TEXT,
    pending_reserved BIGINT NOT NULL DEFAULT 0 CHECK (pending_reserved >= 0),
    available_reserved BIGINT NOT NULL DEFAULT 0 CHECK (available_reserved >= 0),
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    CHECK (pending_reserved + available_reserved = amount)
);
CREATE INDEX IF NOT EXISTS refunds_payment_intent_idx
    ON refunds (payment_intent_id, created_at DESC);

CREATE TABLE IF NOT EXISTS ledger_accounts (
    id TEXT PRIMARY KEY,
    account_code TEXT NOT NULL,
    owner_id TEXT NOT NULL,
    currency CHAR(3) NOT NULL,
    normal_side TEXT NOT NULL CHECK (normal_side IN ('debit', 'credit')),
    created_at TIMESTAMPTZ NOT NULL,
    UNIQUE (account_code, owner_id, currency)
);

CREATE TABLE IF NOT EXISTS ledger_journal_entries (
    id TEXT PRIMARY KEY,
    merchant_id TEXT NOT NULL,
    reference_type TEXT NOT NULL,
    reference_id TEXT NOT NULL,
    currency CHAR(3) NOT NULL,
    description TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    UNIQUE (reference_type, reference_id)
);
CREATE INDEX IF NOT EXISTS ledger_journals_merchant_idx
    ON ledger_journal_entries (merchant_id, currency, created_at DESC);

CREATE TABLE IF NOT EXISTS ledger_postings (
    id TEXT PRIMARY KEY,
    journal_entry_id TEXT NOT NULL REFERENCES ledger_journal_entries(id),
    account_id TEXT NOT NULL REFERENCES ledger_accounts(id),
    line_number INTEGER NOT NULL CHECK (line_number > 0),
    debit BIGINT NOT NULL DEFAULT 0 CHECK (debit >= 0),
    credit BIGINT NOT NULL DEFAULT 0 CHECK (credit >= 0),
    CHECK ((debit > 0 AND credit = 0) OR (credit > 0 AND debit = 0)),
    UNIQUE (journal_entry_id, line_number)
);
CREATE INDEX IF NOT EXISTS ledger_postings_account_idx
    ON ledger_postings (account_id, journal_entry_id);

CREATE TABLE IF NOT EXISTS payouts (
    id TEXT PRIMARY KEY,
    merchant_id TEXT NOT NULL,
    currency CHAR(3) NOT NULL,
    amount BIGINT NOT NULL CHECK (amount > 0),
    status TEXT NOT NULL CHECK (status IN ('pending', 'paid')),
    destination TEXT,
    processor_reference TEXT,
    created_at TIMESTAMPTZ NOT NULL,
    paid_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS payouts_merchant_idx
    ON payouts (merchant_id, currency, created_at DESC);
ALTER TABLE payment_intents
    DROP CONSTRAINT IF EXISTS payment_intents_refund_amounts_check;
ALTER TABLE payment_intents
    ADD CONSTRAINT payment_intents_refund_amounts_check
    CHECK (amount_refunded + amount_refund_pending <= amount_received);
