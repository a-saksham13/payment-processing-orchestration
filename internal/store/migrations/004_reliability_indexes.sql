-- Support bounded reconciliation scans without changing financial records.
CREATE INDEX IF NOT EXISTS payment_intents_processing_reconcile_idx
    ON payment_intents (updated_at, id)
    WHERE status = 'processing';

CREATE INDEX IF NOT EXISTS refunds_pending_reconcile_idx
    ON refunds (created_at, id)
    WHERE status = 'pending';
