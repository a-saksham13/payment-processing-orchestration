package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/example/payrail/internal/domain"
)

func (r *PostgresRepository) SaveCapturedPaymentState(intent domain.PaymentIntent, attempt *domain.PaymentAttempt, event domain.OutboxEvent, capture domain.Capture, journal domain.LedgerJournalEntry) error {
	if err := validateCaptureRecord(intent, capture); err != nil {
		return &CapturePersistenceError{Stage: "validate_capture_record", Detail: err.Error(), Cause: ErrConflict}
	}
	if err := validateFinancialEvent(event, "payment_intent.succeeded", intent.ID); err != nil {
		return &CapturePersistenceError{Stage: "validate_success_event", Detail: err.Error(), Cause: err}
	}
	if err := validateCaptureJournal(capture, journal); err != nil {
		return &CapturePersistenceError{Stage: "validate_capture_journal", Detail: err.Error(), Cause: err}
	}
	tx, err := r.db.Begin()
	if err != nil {
		return &CapturePersistenceError{Stage: "begin_transaction", Cause: err}
	}
	if err := updatePaymentIntent(tx, intent); err != nil {
		_ = tx.Rollback()
		detail := fmt.Sprintf("expected PaymentIntent version %d", paymentVersionOrInitial(intent.Version))
		return &CapturePersistenceError{Stage: "update_payment_intent", Detail: detail, Cause: err}
	}
	if attempt != nil {
		if attempt.PaymentIntentID != intent.ID {
			_ = tx.Rollback()
			return &CapturePersistenceError{Stage: "validate_attempt", Detail: "attempt belongs to a different PaymentIntent", Cause: ErrConflict}
		}
		if err := saveAttempt(tx, *attempt); err != nil {
			_ = tx.Rollback()
			return &CapturePersistenceError{Stage: "save_attempt", Detail: fmt.Sprintf("attempt_id=%s", attempt.ID), Cause: err}
		}
	}
	// Serialize every operation that can change the merchant's pending ledger
	// balance, including zero-net captures, with settlement batch creation.
	if err := lockFinancialAccounts(tx, journal, []ledgerAccountKey{{code: domain.AccountMerchantPending, ownerID: capture.MerchantID, currency: capture.Currency}}); err != nil {
		_ = tx.Rollback()
		return &CapturePersistenceError{Stage: "lock_financial_accounts", Cause: err}
	}
	if err := insertCapture(tx, capture); err != nil {
		_ = tx.Rollback()
		return &CapturePersistenceError{Stage: "insert_capture", Detail: fmt.Sprintf("payment_intent_id=%s processor_capture_id=%s", capture.PaymentIntentID, capture.ProcessorCaptureID), Cause: err}
	}
	if err := insertLedgerJournal(tx, journal); err != nil {
		_ = tx.Rollback()
		return &CapturePersistenceError{Stage: "insert_ledger_journal", Detail: fmt.Sprintf("journal_id=%s reference_id=%s", journal.ID, journal.ReferenceID), Cause: err}
	}
	if err := insertOutboxEvent(tx, event); err != nil {
		_ = tx.Rollback()
		return &CapturePersistenceError{Stage: "insert_outbox_event", Detail: fmt.Sprintf("event_id=%s", event.ID), Cause: err}
	}
	if err := mapSQLError(tx.Commit()); err != nil {
		return &CapturePersistenceError{Stage: "commit_transaction", Cause: err}
	}
	return nil
}

func insertCapture(tx *sql.Tx, capture domain.Capture) error {
	_, err := tx.Exec(`INSERT INTO captures (
		id, payment_intent_id, merchant_id, processor_capture_id, processor_reference,
		amount, fee_amount, net_amount, currency, captured_at, settlement_batch_id
	) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		capture.ID, capture.PaymentIntentID, capture.MerchantID, capture.ProcessorCaptureID,
		nullableString(capture.ProcessorReference), capture.Amount, capture.FeeAmount,
		capture.NetAmount, capture.Currency, capture.CapturedAt, nullableString(capture.SettlementBatchID))
	return mapSQLError(err)
}

const captureColumns = `id, payment_intent_id, merchant_id, processor_capture_id,
	COALESCE(processor_reference,''), amount, fee_amount, net_amount, currency,
	captured_at, COALESCE(settlement_batch_id,'')`

func scanCapture(row rowScanner) (domain.Capture, error) {
	var capture domain.Capture
	err := row.Scan(&capture.ID, &capture.PaymentIntentID, &capture.MerchantID,
		&capture.ProcessorCaptureID, &capture.ProcessorReference, &capture.Amount,
		&capture.FeeAmount, &capture.NetAmount, &capture.Currency,
		&capture.CapturedAt, &capture.SettlementBatchID)
	return capture, err
}

func (r *PostgresRepository) ListPendingRefunds(limit int) ([]domain.Refund, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := r.db.Query(`SELECT `+refundColumns+` FROM refunds
		WHERE status=$1 ORDER BY created_at ASC, id ASC LIMIT $2`,
		string(domain.RefundPending), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]domain.Refund, 0)
	for rows.Next() {
		refund, scanErr := scanRefund(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		result = append(result, refund)
	}
	return result, rows.Err()
}

// ClaimPendingRefunds atomically leases due refund reservations. Row-level
// locking with SKIP LOCKED ensures that multiple PayRail instances cannot
// process the same pending refund concurrently. Expired leases are reclaimable.
func (r *PostgresRepository) ClaimPendingRefunds(workerID string, limit int, lease time.Duration, now time.Time) ([]domain.Refund, error) {
	if strings.TrimSpace(workerID) == "" || lease <= 0 {
		return nil, ErrConflict
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	now = now.UTC()
	rows, err := r.db.Query(`WITH claimable AS (
		SELECT id AS claim_id FROM refunds
		WHERE status=$1 AND reconcile_after <= $2
		  AND (reconciliation_locked_until IS NULL OR reconciliation_locked_until <= $2)
		ORDER BY reconcile_after ASC, created_at ASC, id ASC
		FOR UPDATE SKIP LOCKED
		LIMIT $3
	)
	UPDATE refunds AS refund
	SET reconciliation_locked_by=$4, reconciliation_locked_until=$5
	FROM claimable
	WHERE refund.id=claimable.claim_id
	RETURNING `+refundColumns,
		string(domain.RefundPending), now, limit, workerID, now.Add(lease))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]domain.Refund, 0)
	for rows.Next() {
		refund, scanErr := scanRefund(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		result = append(result, refund)
	}
	return result, rows.Err()
}

// ReleasePendingRefundClaim releases only a lease still owned by workerID.
func (r *PostgresRepository) ReleasePendingRefundClaim(refundID, workerID string) error {
	_, err := r.db.Exec(`UPDATE refunds
		SET reconciliation_locked_by=NULL, reconciliation_locked_until=NULL
		WHERE id=$1 AND reconciliation_locked_by=$2`, refundID, workerID)
	return err
}

// DeferPendingRefundReconciliation persists bounded exponential backoff and
// releases the worker lease in one statement. As with payment reconciliation,
// worker metadata is kept separate from the refund's financial state.
func (r *PostgresRepository) DeferPendingRefundReconciliation(refundID, workerID string, now time.Time) error {
	result, err := r.db.Exec(`UPDATE refunds
		SET reconcile_after=CASE
			WHEN status=$4 THEN $3::timestamptz + make_interval(secs => LEAST(
				300.0::double precision,
				5.0::double precision * power(2.0::double precision, LEAST(reconciliation_failures, 6)::double precision)
			))
			ELSE reconcile_after
		END,
		reconciliation_failures=CASE WHEN status=$4 THEN reconciliation_failures+1 ELSE 0 END,
		reconciliation_locked_by=NULL, reconciliation_locked_until=NULL
		WHERE id=$1 AND reconciliation_locked_by=$2`,
		refundID, workerID, now.UTC(), string(domain.RefundPending))
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrConflict
	}
	return nil
}

// MarkRefundReconciliationEligible shortens the initial grace period only
// after the API's processor call has returned an ambiguous outcome.
func (r *PostgresRepository) MarkRefundReconciliationEligible(refundID string, now time.Time) error {
	_, err := r.db.Exec(`UPDATE refunds
		SET reconcile_after=LEAST(reconcile_after, $2::timestamptz)
		WHERE id=$1 AND status=$3`, refundID, now.UTC(), string(domain.RefundPending))
	return err
}

func (r *PostgresRepository) GetCaptureByPaymentIntent(paymentIntentID string) (domain.Capture, error) {
	capture, err := scanCapture(r.db.QueryRow(`SELECT `+captureColumns+` FROM captures WHERE payment_intent_id=$1`, paymentIntentID))
	return capture, mapSQLError(err)
}

func (r *PostgresRepository) ListUnsettledCaptures(merchantID, currency string) ([]domain.Capture, error) {
	rows, err := r.db.Query(`SELECT `+captureColumns+` FROM captures
		WHERE merchant_id=$1 AND currency=$2 AND settlement_batch_id IS NULL
		ORDER BY captured_at, id`, merchantID, currency)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]domain.Capture, 0)
	for rows.Next() {
		capture, scanErr := scanCapture(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		result = append(result, capture)
	}
	return result, rows.Err()
}

func ledgerAccountID(code, ownerID, currency string) string {
	// Account IDs are deterministic so every transaction resolves the same
	// account row without needing a separate account-creation API.
	return "la_" + stableHash(code + "\x00" + ownerID + "\x00" + currency)[:24]
}

func stableHash(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func ledgerNormalSide(code string) string {
	switch code {
	case domain.AccountProcessorClearing:
		return "debit"
	default:
		return "credit"
	}
}

func ensureLedgerAccount(tx *sql.Tx, code, ownerID, currency string, createdAt time.Time) (string, error) {
	id := ledgerAccountID(code, ownerID, currency)
	_, err := tx.Exec(`INSERT INTO ledger_accounts (id, account_code, owner_id, currency, normal_side, created_at)
		VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (account_code, owner_id, currency) DO NOTHING`,
		id, code, ownerID, currency, ledgerNormalSide(code), createdAt)
	if err != nil {
		return "", err
	}
	return id, nil
}

type ledgerAccountKey struct {
	code     string
	ownerID  string
	currency string
}

// lockFinancialAccounts creates and locks every account touched by a journal
// plus any additional accounts used for balance checks. Sorting the resulting
// account IDs gives concurrent financial transactions a consistent lock order.
func lockFinancialAccounts(tx *sql.Tx, journal domain.LedgerJournalEntry, extra []ledgerAccountKey) error {
	keys := append([]ledgerAccountKey(nil), extra...)
	for _, line := range journal.Lines {
		keys = append(keys, ledgerAccountKey{code: line.AccountCode, ownerID: line.OwnerID, currency: journal.Currency})
	}
	ids := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		id, err := ensureLedgerAccount(tx, key.code, key.ownerID, key.currency, time.Now().UTC())
		if err != nil {
			return err
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		var lockedID string
		if err := tx.QueryRow(`SELECT id FROM ledger_accounts WHERE id=$1 FOR UPDATE`, id).Scan(&lockedID); err != nil {
			return err
		}
	}
	return nil
}

func ledgerBalanceTx(tx *sql.Tx, ownerID, currency, accountCode string) (int64, error) {
	id, err := ensureLedgerAccount(tx, accountCode, ownerID, currency, time.Now().UTC())
	if err != nil {
		return 0, err
	}
	var balance int64
	err = tx.QueryRow(`SELECT COALESCE(SUM(p.credit - p.debit), 0)
		FROM ledger_postings p WHERE p.account_id=$1`, id).Scan(&balance)
	return balance, err
}

func insertLedgerJournal(tx *sql.Tx, journal domain.LedgerJournalEntry) error {
	if err := journal.Validate(); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO ledger_journal_entries (
		id, merchant_id, reference_type, reference_id, currency, description, created_at
	) VALUES ($1,$2,$3,$4,$5,$6,$7)`, journal.ID, journal.MerchantID,
		journal.ReferenceType, journal.ReferenceID, journal.Currency,
		journal.Description, journal.CreatedAt)
	if err != nil {
		return mapSQLError(err)
	}
	for index, line := range journal.Lines {
		accountID, err := ensureLedgerAccount(tx, line.AccountCode, line.OwnerID, journal.Currency, journal.CreatedAt)
		if err != nil {
			return err
		}
		postingID := fmt.Sprintf("%s_line_%02d", journal.ID, index+1)
		if _, err := tx.Exec(`INSERT INTO ledger_postings (
			id, journal_entry_id, account_id, line_number, debit, credit
		) VALUES ($1,$2,$3,$4,$5,$6)`, postingID, journal.ID, accountID,
			index+1, line.Debit, line.Credit); err != nil {
			return mapSQLError(err)
		}
	}
	return nil
}

func (r *PostgresRepository) ReserveRefund(refund domain.Refund, journal domain.LedgerJournalEntry, event domain.OutboxEvent) error {
	if refund.ReconcileAfter.IsZero() {
		refund.ReconcileAfter = refund.CreatedAt.Add(defaultRefundReconciliationGracePeriod)
	}
	if err := validateRefundReservationJournal(refund, journal); err != nil {
		return err
	}
	if err := validateFinancialEvent(event, "refund.created", refund.ID); err != nil {
		return err
	}
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	intent, err := scanPaymentIntent(tx.QueryRow(`SELECT `+paymentIntentColumns+` FROM payment_intents WHERE id=$1 FOR UPDATE`, refund.PaymentIntentID))
	if err != nil {
		_ = tx.Rollback()
		return mapSQLError(err)
	}
	if intent.Status != domain.StatusSucceeded || intent.MerchantID != refund.MerchantID || intent.Currency != refund.Currency ||
		refund.ID == "" || refund.Status != domain.RefundPending || refund.Amount <= 0 || refund.Amount > intent.AmountReceived-intent.AmountRefunded-intent.AmountRefundPending {
		_ = tx.Rollback()
		return ErrConflict
	}
	var captureID string
	if err := tx.QueryRow(`SELECT id FROM captures WHERE payment_intent_id=$1`, intent.ID).Scan(&captureID); err != nil {
		_ = tx.Rollback()
		return mapSQLError(err)
	}
	if captureID != refund.CaptureID {
		_ = tx.Rollback()
		return ErrConflict
	}
	if err := lockFinancialAccounts(tx, journal, []ledgerAccountKey{
		{code: domain.AccountMerchantPending, ownerID: refund.MerchantID, currency: refund.Currency},
		{code: domain.AccountMerchantAvailable, ownerID: refund.MerchantID, currency: refund.Currency},
		{code: domain.AccountMerchantRefundPayable, ownerID: refund.MerchantID, currency: refund.Currency},
	}); err != nil {
		_ = tx.Rollback()
		return err
	}
	pending, err := ledgerBalanceTx(tx, refund.MerchantID, refund.Currency, domain.AccountMerchantPending)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if refund.PendingReserved > max64(pending, 0) {
		_ = tx.Rollback()
		return ErrConflict
	}
	intent.AmountRefundPending += refund.Amount
	intent.UpdatedAt = refund.UpdatedAt
	if err := updatePaymentIntent(tx, intent); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.Exec(`INSERT INTO refunds (
		id, payment_intent_id, capture_id, merchant_id, amount, currency, status,
		reason, processor_reference, failure_code, pending_reserved, available_reserved,
		created_at, updated_at, reconcile_after, reconciliation_failures,
		reconciliation_locked_by, reconciliation_locked_until
	) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NULL,NULL,$9,$10,$11,$12,$13,0,NULL,NULL)`,
		refund.ID, refund.PaymentIntentID, refund.CaptureID, refund.MerchantID,
		refund.Amount, refund.Currency, string(refund.Status), nullableString(refund.Reason),
		refund.PendingReserved, refund.AvailableReserved, refund.CreatedAt, refund.UpdatedAt,
		refund.ReconcileAfter); err != nil {
		_ = tx.Rollback()
		return mapSQLError(err)
	}
	if err := insertLedgerJournal(tx, journal); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := insertOutboxEvent(tx, event); err != nil {
		_ = tx.Rollback()
		return err
	}
	return mapSQLError(tx.Commit())
}

func (r *PostgresRepository) CompleteRefund(refundID, processorReference string, journal domain.LedgerJournalEntry, event domain.OutboxEvent, now time.Time) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	refund, err := scanRefund(tx.QueryRow(`SELECT `+refundColumns+` FROM refunds WHERE id=$1 FOR UPDATE`, refundID))
	if err != nil {
		_ = tx.Rollback()
		return mapSQLError(err)
	}
	if refund.Status == domain.RefundSucceeded {
		// Two paths may observe the same processor result. If the first path
		// already finalized this exact processor operation, the second is an
		// idempotent replay and must not append another journal or event.
		if refund.ProcessorReference == processorReference {
			_ = tx.Rollback()
			return nil
		}
		_ = tx.Rollback()
		return ErrConflict
	}
	if refund.Status != domain.RefundPending {
		_ = tx.Rollback()
		return ErrConflict
	}
	intent, err := scanPaymentIntent(tx.QueryRow(`SELECT `+paymentIntentColumns+` FROM payment_intents WHERE id=$1 FOR UPDATE`, refund.PaymentIntentID))
	if err != nil {
		_ = tx.Rollback()
		return mapSQLError(err)
	}
	if intent.AmountRefundPending < refund.Amount {
		_ = tx.Rollback()
		return ErrConflict
	}
	if err := lockFinancialAccounts(tx, journal, []ledgerAccountKey{
		{code: domain.AccountMerchantRefundPayable, ownerID: refund.MerchantID, currency: refund.Currency},
	}); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := validateRefundCompletionJournal(refund, journal); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := validateFinancialEvent(event, "refund.updated", refund.ID); err != nil {
		_ = tx.Rollback()
		return err
	}
	intent.AmountRefundPending -= refund.Amount
	intent.AmountRefunded += refund.Amount
	intent.UpdatedAt = now
	if err := updatePaymentIntent(tx, intent); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.Exec(`UPDATE refunds SET status=$2, processor_reference=$3, updated_at=$4,
		reconciliation_failures=0, reconciliation_locked_by=NULL, reconciliation_locked_until=NULL WHERE id=$1`,
		refund.ID, string(domain.RefundSucceeded), nullableString(processorReference), now); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := insertLedgerJournal(tx, journal); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := insertOutboxEvent(tx, event); err != nil {
		_ = tx.Rollback()
		return err
	}
	return mapSQLError(tx.Commit())
}

const refundColumns = `id, payment_intent_id, capture_id, merchant_id, amount, currency,
	status, COALESCE(reason,''), COALESCE(processor_reference,''), COALESCE(failure_code,''),
	pending_reserved, available_reserved, created_at, updated_at, reconcile_after,
	reconciliation_failures, COALESCE(reconciliation_locked_by,''),
	COALESCE(reconciliation_locked_until, 'epoch'::timestamptz)`

func scanRefund(row rowScanner) (domain.Refund, error) {
	var refund domain.Refund
	var status string
	err := row.Scan(&refund.ID, &refund.PaymentIntentID, &refund.CaptureID, &refund.MerchantID,
		&refund.Amount, &refund.Currency, &status, &refund.Reason, &refund.ProcessorReference,
		&refund.FailureCode, &refund.PendingReserved, &refund.AvailableReserved,
		&refund.CreatedAt, &refund.UpdatedAt, &refund.ReconcileAfter,
		&refund.ReconciliationFailures, &refund.ReconciliationLockedBy,
		&refund.ReconciliationLockedUntil)
	refund.Status = domain.RefundStatus(status)
	return refund, err
}

func (r *PostgresRepository) GetRefund(id string) (domain.Refund, error) {
	refund, err := scanRefund(r.db.QueryRow(`SELECT `+refundColumns+` FROM refunds WHERE id=$1`, id))
	return refund, mapSQLError(err)
}

func (r *PostgresRepository) ListRefunds(paymentIntentID string, limit int) ([]domain.Refund, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := r.db.Query(`SELECT `+refundColumns+` FROM refunds WHERE payment_intent_id=$1 ORDER BY created_at DESC LIMIT $2`, paymentIntentID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]domain.Refund, 0)
	for rows.Next() {
		refund, scanErr := scanRefund(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		result = append(result, refund)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(result) == 0 {
		if _, err := r.GetPaymentIntent(paymentIntentID); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (r *PostgresRepository) GetBalance(merchantID, currency string) (domain.Balance, error) {
	balance := domain.Balance{MerchantID: merchantID, Currency: currency}
	rows, err := r.db.Query(`SELECT a.account_code, COALESCE(SUM(p.credit - p.debit), 0)
		FROM ledger_accounts a LEFT JOIN ledger_postings p ON p.account_id=a.id
		WHERE a.owner_id=$1 AND a.currency=$2
		AND a.account_code IN ($3,$4,$5,$6)
		GROUP BY a.account_code`, merchantID, currency,
		domain.AccountMerchantPending, domain.AccountMerchantAvailable,
		domain.AccountMerchantRefundPayable, domain.AccountMerchantPayoutInTransit)
	if err != nil {
		return balance, err
	}
	defer rows.Close()
	for rows.Next() {
		var code string
		var amount int64
		if err := rows.Scan(&code, &amount); err != nil {
			return balance, err
		}
		switch code {
		case domain.AccountMerchantPending:
			balance.Pending = amount
		case domain.AccountMerchantAvailable:
			balance.Available = amount
		case domain.AccountMerchantRefundPayable:
			balance.RefundsPending = amount
		case domain.AccountMerchantPayoutInTransit:
			balance.InTransit = amount
		}
	}
	return balance, rows.Err()
}

func (r *PostgresRepository) ListLedgerJournalEntries(merchantID, currency string, limit int) ([]domain.LedgerJournalEntry, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := r.db.Query(`SELECT id, merchant_id, reference_type, reference_id, currency, description, created_at
		FROM ledger_journal_entries WHERE merchant_id=$1 AND currency=$2
		ORDER BY created_at DESC, id DESC LIMIT $3`, merchantID, currency, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]domain.LedgerJournalEntry, 0)
	for rows.Next() {
		var journal domain.LedgerJournalEntry
		if err := rows.Scan(&journal.ID, &journal.MerchantID, &journal.ReferenceType,
			&journal.ReferenceID, &journal.Currency, &journal.Description, &journal.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, journal)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for i := range result {
		lineRows, err := r.db.Query(`SELECT a.account_code, a.owner_id, p.debit, p.credit
			FROM ledger_postings p JOIN ledger_accounts a ON a.id=p.account_id
			WHERE p.journal_entry_id=$1 ORDER BY p.line_number`, result[i].ID)
		if err != nil {
			return nil, err
		}
		for lineRows.Next() {
			var line domain.LedgerLine
			if err := lineRows.Scan(&line.AccountCode, &line.OwnerID, &line.Debit, &line.Credit); err != nil {
				lineRows.Close()
				return nil, err
			}
			result[i].Lines = append(result[i].Lines, line)
		}
		if err := lineRows.Err(); err != nil {
			lineRows.Close()
			return nil, err
		}
		lineRows.Close()
	}
	return result, nil
}

func (r *PostgresRepository) CreateSettlementBatch(batch domain.SettlementBatch, journal domain.LedgerJournalEntry, captureIDs []string) error {
	if batch.ID == "" || batch.MerchantID == "" || batch.Amount <= 0 || len(captureIDs) == 0 || batch.CaptureCount != len(captureIDs) {
		return ErrConflict
	}
	if err := validateSettlementJournal(batch, journal); err != nil {
		return err
	}
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	if err := lockFinancialAccounts(tx, journal, []ledgerAccountKey{
		{code: domain.AccountMerchantPending, ownerID: batch.MerchantID, currency: batch.Currency},
		{code: domain.AccountMerchantAvailable, ownerID: batch.MerchantID, currency: batch.Currency},
	}); err != nil {
		_ = tx.Rollback()
		return err
	}
	pending, err := ledgerBalanceTx(tx, batch.MerchantID, batch.Currency, domain.AccountMerchantPending)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if batch.Amount != pending {
		_ = tx.Rollback()
		return ErrConflict // The pre-transaction balance snapshot is stale.
	}
	if err := validateSettlementJournal(batch, journal); err != nil {
		_ = tx.Rollback()
		return err
	}
	seen := make(map[string]struct{}, len(captureIDs))
	for _, captureID := range captureIDs {
		if _, duplicate := seen[captureID]; duplicate {
			_ = tx.Rollback()
			return ErrConflict
		}
		seen[captureID] = struct{}{}
	}
	// Lock and compare the complete unsettled capture set inside this same
	// transaction. A capture committed between the service's read and this
	// transaction causes a clean conflict instead of a mismatched batch.
	rows, err := tx.Query(`SELECT id FROM captures
		WHERE merchant_id=$1 AND currency=$2 AND settlement_batch_id IS NULL
		ORDER BY id FOR UPDATE`, batch.MerchantID, batch.Currency)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	currentIDs := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			_ = tx.Rollback()
			return err
		}
		currentIDs[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		_ = tx.Rollback()
		return err
	}
	if err := rows.Close(); err != nil {
		_ = tx.Rollback()
		return err
	}
	if len(currentIDs) != len(seen) {
		_ = tx.Rollback()
		return ErrConflict
	}
	for id := range currentIDs {
		if _, included := seen[id]; !included {
			_ = tx.Rollback()
			return ErrConflict
		}
	}
	if _, err := tx.Exec(`INSERT INTO settlement_batches (id, merchant_id, currency, amount, capture_count, status, created_at, settled_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, batch.ID, batch.MerchantID, batch.Currency,
		batch.Amount, batch.CaptureCount, batch.Status, batch.CreatedAt, batch.SettledAt); err != nil {
		_ = tx.Rollback()
		return mapSQLError(err)
	}
	if err := insertLedgerJournal(tx, journal); err != nil {
		_ = tx.Rollback()
		return err
	}
	for _, captureID := range captureIDs {
		if _, err := tx.Exec(`UPDATE captures SET settlement_batch_id=$2 WHERE id=$1 AND settlement_batch_id IS NULL`, captureID, batch.ID); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return mapSQLError(tx.Commit())
}

func (r *PostgresRepository) GetSettlementBatch(id string) (domain.SettlementBatch, error) {
	var batch domain.SettlementBatch
	err := r.db.QueryRow(`SELECT id, merchant_id, currency, amount, capture_count, status, created_at, settled_at
		FROM settlement_batches WHERE id=$1`, id).Scan(&batch.ID, &batch.MerchantID, &batch.Currency,
		&batch.Amount, &batch.CaptureCount, &batch.Status, &batch.CreatedAt, &batch.SettledAt)
	return batch, mapSQLError(err)
}

func (r *PostgresRepository) CreatePayout(payout domain.Payout, journal domain.LedgerJournalEntry) error {
	if payout.ID == "" || payout.MerchantID == "" || payout.Amount <= 0 || payout.Status != domain.PayoutPending {
		return ErrConflict
	}
	if err := validatePayoutInitiationJournal(payout, journal); err != nil {
		return err
	}
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	if err := lockFinancialAccounts(tx, journal, []ledgerAccountKey{
		{code: domain.AccountMerchantAvailable, ownerID: payout.MerchantID, currency: payout.Currency},
		{code: domain.AccountMerchantPayoutInTransit, ownerID: payout.MerchantID, currency: payout.Currency},
	}); err != nil {
		_ = tx.Rollback()
		return err
	}
	available, err := ledgerBalanceTx(tx, payout.MerchantID, payout.Currency, domain.AccountMerchantAvailable)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if payout.Amount > available {
		_ = tx.Rollback()
		return ErrConflict
	}
	if _, err := tx.Exec(`INSERT INTO payouts (id, merchant_id, currency, amount, status, destination, processor_reference, created_at, paid_at)
		VALUES ($1,$2,$3,$4,$5,$6,NULL,$7,NULL)`, payout.ID, payout.MerchantID,
		payout.Currency, payout.Amount, string(payout.Status), nullableString(payout.Destination), payout.CreatedAt); err != nil {
		_ = tx.Rollback()
		return mapSQLError(err)
	}
	if err := insertLedgerJournal(tx, journal); err != nil {
		_ = tx.Rollback()
		return err
	}
	return mapSQLError(tx.Commit())
}

func (r *PostgresRepository) GetPayout(id string) (domain.Payout, error) {
	var payout domain.Payout
	var status string
	err := r.db.QueryRow(`SELECT id, merchant_id, currency, amount, status, COALESCE(destination,''),
		COALESCE(processor_reference,''), created_at, paid_at FROM payouts WHERE id=$1`, id).Scan(
		&payout.ID, &payout.MerchantID, &payout.Currency, &payout.Amount, &status,
		&payout.Destination, &payout.ProcessorReference, &payout.CreatedAt, &payout.PaidAt)
	payout.Status = domain.PayoutStatus(status)
	return payout, mapSQLError(err)
}

func (r *PostgresRepository) MarkPayoutPaid(payoutID, processorReference string, journal domain.LedgerJournalEntry, event domain.OutboxEvent, now time.Time) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	var merchantID, currency, status string
	var amount int64
	err = tx.QueryRow(`SELECT merchant_id, currency, amount, status FROM payouts WHERE id=$1 FOR UPDATE`, payoutID).Scan(&merchantID, &currency, &amount, &status)
	if err != nil {
		_ = tx.Rollback()
		return mapSQLError(err)
	}
	if domain.PayoutStatus(status) != domain.PayoutPending {
		_ = tx.Rollback()
		return ErrConflict
	}
	payout := domain.Payout{ID: payoutID, MerchantID: merchantID, Currency: currency, Amount: amount, Status: domain.PayoutPaid}
	if err := lockFinancialAccounts(tx, journal, []ledgerAccountKey{
		{code: domain.AccountMerchantPayoutInTransit, ownerID: merchantID, currency: currency},
	}); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := validatePayoutCompletionJournal(payout, journal); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := validateFinancialEvent(event, "payout.paid", payoutID); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.Exec(`UPDATE payouts SET status=$2, processor_reference=$3, paid_at=$4 WHERE id=$1`,
		payoutID, string(domain.PayoutPaid), nullableString(processorReference), now); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := insertLedgerJournal(tx, journal); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := insertOutboxEvent(tx, event); err != nil {
		_ = tx.Rollback()
		return err
	}
	return mapSQLError(tx.Commit())
}
