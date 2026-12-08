-- Persist the exact capture amount before calling the processor. This allows
-- reconciliation to safely retry a capture after a process crash.
ALTER TABLE payment_intents
    ADD COLUMN IF NOT EXISTS pending_capture_amount BIGINT NOT NULL DEFAULT 0
    CHECK (pending_capture_amount >= 0 AND pending_capture_amount <= amount);
