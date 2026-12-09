-- Persist when a processing payment may be reconciled and lease ownership
-- between worker instances. The epoch default keeps legacy processing rows
-- immediately eligible until the migration backfills their timestamps.
ALTER TABLE payment_intents
    ADD COLUMN IF NOT EXISTS reconcile_after TIMESTAMPTZ NOT NULL DEFAULT 'epoch',
    ADD COLUMN IF NOT EXISTS reconciliation_locked_by TEXT,
    ADD COLUMN IF NOT EXISTS reconciliation_locked_until TIMESTAMPTZ;

UPDATE payment_intents
SET reconcile_after = updated_at
WHERE status = 'processing' AND reconcile_after = 'epoch'::timestamptz;

CREATE INDEX IF NOT EXISTS payment_intents_reconciliation_due_idx
    ON payment_intents (reconcile_after, updated_at, id)
    WHERE status = 'processing';

CREATE INDEX IF NOT EXISTS payment_intents_reconciliation_lease_idx
    ON payment_intents (reconciliation_locked_until)
    WHERE status = 'processing' AND reconciliation_locked_until IS NOT NULL;
