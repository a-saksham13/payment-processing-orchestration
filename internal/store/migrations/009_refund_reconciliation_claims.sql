-- Refund reservations become visible before the API finishes its processor
-- request. Persist eligibility and worker ownership so reconciliation cannot
-- compete with a still-active CreateRefund call.
ALTER TABLE refunds
    ADD COLUMN IF NOT EXISTS reconcile_after TIMESTAMPTZ NOT NULL DEFAULT 'epoch',
    ADD COLUMN IF NOT EXISTS reconciliation_failures INTEGER NOT NULL DEFAULT 0
        CHECK (reconciliation_failures >= 0),
    ADD COLUMN IF NOT EXISTS reconciliation_locked_by TEXT,
    ADD COLUMN IF NOT EXISTS reconciliation_locked_until TIMESTAMPTZ;

-- Existing pending reservations predate the grace/lease model. Backfill them
-- from their last update time so old records remain recoverable, while newly
-- inserted rows receive an explicit eligibility timestamp from the service.
UPDATE refunds
SET reconcile_after = updated_at + INTERVAL '30 seconds'
WHERE status = 'pending' AND reconcile_after = 'epoch'::timestamptz;

CREATE INDEX IF NOT EXISTS refunds_reconciliation_due_idx
    ON refunds (reconcile_after, created_at, id)
    WHERE status = 'pending';

CREATE INDEX IF NOT EXISTS refunds_reconciliation_lease_idx
    ON refunds (reconciliation_locked_until)
    WHERE status = 'pending' AND reconciliation_locked_until IS NOT NULL;