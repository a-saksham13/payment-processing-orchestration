-- Optimistic concurrency token used by all PaymentIntent state mutations.
-- The repository updates a row only when the caller's previously-read version matches.
ALTER TABLE payment_intents
    ADD COLUMN IF NOT EXISTS version BIGINT NOT NULL DEFAULT 1
    CHECK (version >= 1);
