-- Persist bounded retry backoff for processing operations that reconciliation
-- cannot resolve. The value belongs to worker metadata, not the business
-- PaymentIntent version, so deferring work does not create a stale API write.
ALTER TABLE payment_intents
    ADD COLUMN IF NOT EXISTS reconciliation_failures INTEGER NOT NULL DEFAULT 0
    CHECK (reconciliation_failures >= 0);
