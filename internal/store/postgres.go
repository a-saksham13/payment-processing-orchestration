package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/example/payrail/internal/domain"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

const (
	// PostgresPingTimeout bounds initial connection validation.
	PostgresPingTimeout = 10 * time.Second
	// PostgresMigrationTimeout gives a fresh database time to apply the complete schema.
	PostgresMigrationTimeout = 60 * time.Second
	// PostgresInitializationTimeout is the outer budget required by callers. It
	// must exceed the sequential ping and migration budgets.
	PostgresInitializationTimeout = 75 * time.Second
)

// PostgresRepository is the durable implementation of the payment, outbox,
// and idempotency repositories. The pgx stdlib driver is registered by the
// command when the binary is built with the postgres build tag.
type PostgresRepository struct {
	db *sql.DB
}

func OpenPostgresRepository(ctx context.Context, connectionString string) (*PostgresRepository, error) {
	if strings.TrimSpace(connectionString) == "" {
		return nil, errors.New("DATABASE_URL is empty")
	}
	if !containsString(sql.Drivers(), "pgx") {
		return nil, errors.New("PostgreSQL driver is not registered; build PayRail with -tags postgres")
	}

	db, err := sql.Open("pgx", connectionString)
	if err != nil {
		return nil, fmt.Errorf("open PostgreSQL connection: %w", err)
	}
	db.SetMaxOpenConns(20)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)

	// Connection establishment and schema migration have different cost
	// profiles. Keep the ping bounded, but do not reuse its short deadline for
	// the complete migration set (especially on a brand-new integration DB).
	pingCtx, cancelPing := context.WithTimeout(ctx, PostgresPingTimeout)
	if err := db.PingContext(pingCtx); err != nil {
		cancelPing()
		_ = db.Close()
		return nil, fmt.Errorf("connect to PostgreSQL (ping timeout %s): %w", PostgresPingTimeout, err)
	}
	cancelPing()

	repository := &PostgresRepository{db: db}
	migrationCtx, cancelMigrations := context.WithTimeout(ctx, PostgresMigrationTimeout)
	migrationStarted := time.Now()
	err = repository.runMigrations(migrationCtx)
	cancelMigrations()
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf(
			"run database migrations (budget %s, elapsed %s): %w",
			PostgresMigrationTimeout,
			time.Since(migrationStarted).Round(time.Millisecond),
			err,
		)
	}
	return repository, nil
}

func (r *PostgresRepository) Close() error { return r.db.Close() }

func (r *PostgresRepository) runMigrations(ctx context.Context) error {
	bootstrapStarted := time.Now()
	if _, err := r.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version TEXT PRIMARY KEY,
		applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		return fmt.Errorf("initialize schema_migrations after %s: %w", time.Since(bootstrapStarted).Round(time.Millisecond), err)
	}
	entries, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		return fmt.Errorf("list embedded migrations: %w", err)
	}
	sort.Strings(entries)
	for _, path := range entries {
		version := strings.TrimSuffix(strings.TrimPrefix(path, "migrations/"), ".sql")
		migrationStarted := time.Now()
		stage := "begin transaction"
		script, err := migrationFiles.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", version, err)
		}
		tx, err := r.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("migration %s %s after %s: %w", version, stage, time.Since(migrationStarted).Round(time.Millisecond), err)
		}
		// The transaction-scoped advisory lock prevents two application
		// instances from applying the same migration simultaneously.
		stage = "acquire advisory lock"
		if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(731946201)`); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %s %s after %s: %w", version, stage, time.Since(migrationStarted).Round(time.Millisecond), err)
		}
		stage = "check migration history"
		var exists bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, version).Scan(&exists); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %s %s after %s: %w", version, stage, time.Since(migrationStarted).Round(time.Millisecond), err)
		}
		if exists {
			_ = tx.Rollback()
			continue
		}
		// Execute one statement at a time. This works with PostgreSQL drivers
		// that use the extended query protocol, which rejects multi-command
		// prepared statements.
		stage = "execute statements"
		for statementIndex, statement := range strings.Split(string(script), ";") {
			statement = strings.TrimSpace(statement)
			if statement == "" {
				continue
			}
			if _, err = tx.ExecContext(ctx, statement); err != nil {
				stage = fmt.Sprintf("execute statement %d", statementIndex+1)
				break
			}
		}
		if err == nil {
			stage = "record migration history"
			_, err = tx.ExecContext(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, version)
		}
		if err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %s %s after %s: %w", version, stage, time.Since(migrationStarted).Round(time.Millisecond), err)
		}
		stage = "commit transaction"
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("migration %s %s after %s: %w", version, stage, time.Since(migrationStarted).Round(time.Millisecond), err)
		}
	}
	return nil
}

func (r *PostgresRepository) CreatePaymentIntent(p domain.PaymentIntent) error {
	_, err := r.db.Exec(`INSERT INTO payment_intents (
		id, object, customer_id, merchant_id, payment_method_id, amount, currency, status,
		capture_method, confirmation_method, amount_capturable, pending_capture_amount, amount_received,
		amount_refunded, amount_refund_pending, last_payment_error, next_action,
		authorization_id, created_at, updated_at, canceled_at, authentication_done, active_attempt_id, version, reconcile_after
	) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16::jsonb,$17::jsonb,$18,$19,$20,$21,$22,$23,$24,$25)`,
		paymentIntentArgs(p)...)
	return mapSQLError(err)
}

func (r *PostgresRepository) CreatePaymentIntentWithEvent(p domain.PaymentIntent, event domain.OutboxEvent) error {
	if err := validateOutboxEvent(event, p.ID); err != nil {
		return err
	}
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO payment_intents (
		id, object, customer_id, merchant_id, payment_method_id, amount, currency, status,
		capture_method, confirmation_method, amount_capturable, pending_capture_amount, amount_received,
		amount_refunded, amount_refund_pending, last_payment_error, next_action,
		authorization_id, created_at, updated_at, canceled_at, authentication_done, active_attempt_id, version, reconcile_after
	) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16::jsonb,$17::jsonb,$18,$19,$20,$21,$22,$23,$24,$25)`, paymentIntentArgs(p)...); err != nil {
		_ = tx.Rollback()
		return mapSQLError(err)
	}
	if err := insertOutboxEvent(tx, event); err != nil {
		_ = tx.Rollback()
		return err
	}
	return mapSQLError(tx.Commit())
}

func paymentIntentArgs(p domain.PaymentIntent) []any {
	lastError, _ := json.Marshal(p.LastPaymentError)
	nextAction, _ := json.Marshal(p.NextAction)
	return []any{p.ID, p.Object, p.CustomerID, p.MerchantID, nullableString(p.PaymentMethodID), p.Amount,
		p.Currency, string(p.Status), string(p.CaptureMethod), string(p.ConfirmationMethod),
		p.AmountCapturable, p.PendingCaptureAmount, p.AmountReceived, p.AmountRefunded, p.AmountRefundPending,
		nullableJSON(lastError), nullableJSON(nextAction), nullableString(p.AuthorizationID),
		p.CreatedAt, p.UpdatedAt, p.CanceledAt, p.AuthenticationDone, nullableString(p.ActiveAttemptID), paymentVersionOrInitial(p.Version), effectiveReconcileAfter(p.ReconcileAfter)}
}

func nullableJSON(value []byte) any {
	if len(value) == 0 || string(value) == "null" {
		return nil
	}
	return string(value)
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func paymentVersionOrInitial(version int64) int64 {
	if version < 1 {
		return 1
	}
	return version
}

func effectiveReconcileAfter(value time.Time) time.Time {
	if value.IsZero() {
		return time.Unix(0, 0).UTC()
	}
	return value.UTC()
}

const paymentIntentColumns = `id, object, customer_id, merchant_id, COALESCE(payment_method_id,''), amount,
	currency, status, capture_method, confirmation_method, amount_capturable, pending_capture_amount,
	amount_received, amount_refunded, amount_refund_pending, last_payment_error, next_action, COALESCE(authorization_id,''),
	created_at, updated_at, canceled_at, authentication_done, COALESCE(active_attempt_id,''), version, reconcile_after`

type rowScanner interface{ Scan(...any) error }

func scanPaymentIntent(row rowScanner) (domain.PaymentIntent, error) {
	var p domain.PaymentIntent
	var status, captureMethod, confirmationMethod string
	var lastError, nextAction []byte
	var canceledAt sql.NullTime
	err := row.Scan(&p.ID, &p.Object, &p.CustomerID, &p.MerchantID, &p.PaymentMethodID, &p.Amount,
		&p.Currency, &status, &captureMethod, &confirmationMethod, &p.AmountCapturable, &p.PendingCaptureAmount,
		&p.AmountReceived, &p.AmountRefunded, &p.AmountRefundPending, &lastError, &nextAction,
		&p.AuthorizationID, &p.CreatedAt, &p.UpdatedAt, &canceledAt, &p.AuthenticationDone, &p.ActiveAttemptID, &p.Version, &p.ReconcileAfter)
	if err != nil {
		return domain.PaymentIntent{}, err
	}
	p.Status = domain.PaymentIntentStatus(status)
	p.CaptureMethod = domain.CaptureMethod(captureMethod)
	p.ConfirmationMethod = domain.ConfirmationMethod(confirmationMethod)
	if len(lastError) > 0 {
		var value domain.PaymentError
		if err := json.Unmarshal(lastError, &value); err != nil {
			return domain.PaymentIntent{}, err
		}
		p.LastPaymentError = &value
	}
	if len(nextAction) > 0 {
		var value domain.NextAction
		if err := json.Unmarshal(nextAction, &value); err != nil {
			return domain.PaymentIntent{}, err
		}
		p.NextAction = &value
	}
	if canceledAt.Valid {
		p.CanceledAt = &canceledAt.Time
	}
	return p, nil
}

func (r *PostgresRepository) GetPaymentIntent(id string) (domain.PaymentIntent, error) {
	p, err := scanPaymentIntent(r.db.QueryRow(`SELECT `+paymentIntentColumns+` FROM payment_intents WHERE id=$1`, id))
	return p, mapSQLError(err)
}

func (r *PostgresRepository) SavePaymentIntent(p domain.PaymentIntent) error {
	return updatePaymentIntent(r.db, p)
}

func updatePaymentIntent(executor sqlExecutor, p domain.PaymentIntent) error {
	if p.PendingCaptureAmount < 0 || p.PendingCaptureAmount > p.Amount {
		return ErrConflict
	}
	lastError, _ := json.Marshal(p.LastPaymentError)
	nextAction, _ := json.Marshal(p.NextAction)
	result, err := executor.Exec(`UPDATE payment_intents SET
		object=$2, customer_id=$3, merchant_id=$4, payment_method_id=$5, amount=$6, currency=$7,
		status=$8, capture_method=$9, confirmation_method=$10, amount_capturable=$11, pending_capture_amount=$12,
		amount_received=$13, amount_refunded=$14, amount_refund_pending=$15,
		last_payment_error=$16::jsonb, next_action=$17::jsonb,
		authorization_id=$18, updated_at=$19, canceled_at=$20,
		authentication_done=$21, active_attempt_id=$22, reconcile_after=$23,
		reconciliation_failures=CASE WHEN status <> $8 OR $8 <> 'processing' THEN 0 ELSE reconciliation_failures END,
		version=version+1
		WHERE id=$1 AND version=$24`,
		p.ID, p.Object, p.CustomerID, p.MerchantID, nullableString(p.PaymentMethodID), p.Amount,
		p.Currency, string(p.Status), string(p.CaptureMethod), string(p.ConfirmationMethod),
		p.AmountCapturable, p.PendingCaptureAmount, p.AmountReceived, p.AmountRefunded, p.AmountRefundPending,
		nullableJSON(lastError), nullableJSON(nextAction), nullableString(p.AuthorizationID),
		p.UpdatedAt, p.CanceledAt, p.AuthenticationDone, nullableString(p.ActiveAttemptID), effectiveReconcileAfter(p.ReconcileAfter), paymentVersionOrInitial(p.Version))
	if err != nil {
		return mapSQLError(err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrConflict // Optimistic version check failed (or the row was removed).
	}
	return nil
}

type sqlExecutor interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func (r *PostgresRepository) SavePaymentState(p domain.PaymentIntent, attempt *domain.PaymentAttempt, event *domain.OutboxEvent) error {
	if attempt != nil && attempt.PaymentIntentID != p.ID {
		return ErrConflict
	}
	if event != nil {
		if err := validateOutboxEvent(*event, p.ID); err != nil {
			return err
		}
	}
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	if err := updatePaymentIntent(tx, p); err != nil {
		_ = tx.Rollback()
		return err
	}
	if attempt != nil {
		if err := saveAttempt(tx, *attempt); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if event != nil {
		if err := insertOutboxEvent(tx, *event); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return mapSQLError(tx.Commit())
}

func (r *PostgresRepository) CreatePaymentMethod(p domain.PaymentMethod) error {
	_, err := r.db.Exec(`INSERT INTO payment_methods (id, object, type, customer_id, test_scenario, brand, last4, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, p.ID, p.Object, string(p.Type), p.CustomerID,
		string(p.TestScenario), p.Brand, p.Last4, p.CreatedAt)
	return mapSQLError(err)
}

func (r *PostgresRepository) GetPaymentMethod(id string) (domain.PaymentMethod, error) {
	var p domain.PaymentMethod
	var methodType, scenario string
	err := r.db.QueryRow(`SELECT id, object, type, customer_id, test_scenario, brand, last4, created_at
		FROM payment_methods WHERE id=$1`, id).Scan(&p.ID, &p.Object, &methodType,
		&p.CustomerID, &scenario, &p.Brand, &p.Last4, &p.CreatedAt)
	p.Type = domain.PaymentMethodType(methodType)
	p.TestScenario = domain.TestScenario(scenario)
	return p, mapSQLError(err)
}

func (r *PostgresRepository) AddAttempt(a domain.PaymentAttempt) error {
	return insertAttempt(r.db, a)
}

func insertAttempt(executor sqlExecutor, a domain.PaymentAttempt) error {
	_, err := executor.Exec(`INSERT INTO payment_attempts (
		id, payment_intent_id, payment_method_id, attempt_number, status,
		processor_reference, failure_code, failure_message, created_at, updated_at
	) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, a.ID, a.PaymentIntentID,
		a.PaymentMethodID, a.AttemptNumber, string(a.Status), nullableString(a.ProcessorReference),
		nullableString(a.FailureCode), nullableString(a.FailureMessage), a.CreatedAt, a.UpdatedAt)
	return mapSQLError(err)
}

func saveAttempt(executor sqlExecutor, a domain.PaymentAttempt) error {
	result, err := executor.Exec(`INSERT INTO payment_attempts (
		id, payment_intent_id, payment_method_id, attempt_number, status,
		processor_reference, failure_code, failure_message, created_at, updated_at
	) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
	ON CONFLICT (id) DO UPDATE SET status=EXCLUDED.status,
		processor_reference=EXCLUDED.processor_reference, failure_code=EXCLUDED.failure_code,
		failure_message=EXCLUDED.failure_message, updated_at=EXCLUDED.updated_at
	WHERE payment_attempts.payment_intent_id=EXCLUDED.payment_intent_id
	  AND payment_attempts.attempt_number=EXCLUDED.attempt_number
	  AND payment_attempts.payment_method_id=EXCLUDED.payment_method_id`,
		a.ID, a.PaymentIntentID, a.PaymentMethodID, a.AttemptNumber, string(a.Status),
		nullableString(a.ProcessorReference), nullableString(a.FailureCode),
		nullableString(a.FailureMessage), a.CreatedAt, a.UpdatedAt)
	if err != nil {
		return mapSQLError(err)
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

func (r *PostgresRepository) SaveAttempt(a domain.PaymentAttempt) error {
	result, err := r.db.Exec(`UPDATE payment_attempts SET status=$2,
		processor_reference=$3, failure_code=$4, failure_message=$5, updated_at=$6 WHERE id=$1`,
		a.ID, string(a.Status), nullableString(a.ProcessorReference), nullableString(a.FailureCode),
		nullableString(a.FailureMessage), a.UpdatedAt)
	if err != nil {
		return mapSQLError(err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PostgresRepository) ListAttempts(paymentIntentID string) ([]domain.PaymentAttempt, error) {
	rows, err := r.db.Query(`SELECT id, payment_intent_id, payment_method_id, attempt_number,
		status, COALESCE(processor_reference,''), COALESCE(failure_code,''),
		COALESCE(failure_message,''), created_at, updated_at
		FROM payment_attempts WHERE payment_intent_id=$1 ORDER BY attempt_number`, paymentIntentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	attempts := make([]domain.PaymentAttempt, 0)
	for rows.Next() {
		var a domain.PaymentAttempt
		var status string
		if err := rows.Scan(&a.ID, &a.PaymentIntentID, &a.PaymentMethodID, &a.AttemptNumber,
			&status, &a.ProcessorReference, &a.FailureCode, &a.FailureMessage,
			&a.CreatedAt, &a.UpdatedAt); err != nil {
			return nil, err
		}
		a.Status = domain.AttemptStatus(status)
		attempts = append(attempts, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(attempts) == 0 {
		if _, err := r.GetPaymentIntent(paymentIntentID); err != nil {
			return nil, err
		}
	}
	return attempts, nil
}

func insertOutboxEvent(executor sqlExecutor, event domain.OutboxEvent) error {
	status := event.Status
	if status == "" {
		status = domain.OutboxPending
	}
	availableAt := event.AvailableAt
	if availableAt.IsZero() {
		availableAt = event.CreatedAt
	}
	_, err := executor.Exec(`INSERT INTO outbox_events (
		id, event_type, aggregate_id, payload, status, attempts, available_at,
		created_at, last_error
	) VALUES ($1,$2,$3,$4::jsonb,$5,$6,$7,$8,$9)`, event.ID, event.Type,
		event.AggregateID, string(event.Payload), status, event.Attempts, availableAt,
		event.CreatedAt, nullableString(event.LastError))
	return mapSQLError(err)
}

// ListProcessingPaymentIntents is retained as a diagnostic read. The worker
// uses ClaimProcessingPaymentIntents so eligibility and ownership are enforced
// atomically by PostgreSQL.
func (r *PostgresRepository) ListProcessingPaymentIntents(limit int) ([]domain.PaymentIntent, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := r.db.Query(`SELECT `+paymentIntentColumns+` FROM payment_intents
		WHERE status=$1 ORDER BY updated_at ASC, id ASC LIMIT $2`, string(domain.StatusProcessing), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]domain.PaymentIntent, 0)
	for rows.Next() {
		intent, scanErr := scanPaymentIntent(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		result = append(result, intent)
	}
	return result, rows.Err()
}

// ClaimProcessingPaymentIntents atomically claims due PaymentIntents. The CTE
// locks candidate rows with SKIP LOCKED, so concurrent worker instances never
// receive the same active lease. A process crash is recoverable after expiry.
func (r *PostgresRepository) ClaimProcessingPaymentIntents(workerID string, limit int, lease time.Duration, now time.Time) ([]domain.PaymentIntent, error) {
	if strings.TrimSpace(workerID) == "" || lease <= 0 {
		return nil, ErrConflict
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	now = now.UTC()
	rows, err := r.db.Query(`WITH claimable AS (
		SELECT id AS claim_id FROM payment_intents
		WHERE status=$1 AND reconcile_after <= $2
		  AND (reconciliation_locked_until IS NULL OR reconciliation_locked_until <= $2)
		ORDER BY reconcile_after ASC, updated_at ASC, id ASC
		FOR UPDATE SKIP LOCKED
		LIMIT $3
	)
	UPDATE payment_intents AS payment
	SET reconciliation_locked_by=$4, reconciliation_locked_until=$5
	FROM claimable
	WHERE payment.id=claimable.claim_id
	RETURNING `+paymentIntentColumns,
		string(domain.StatusProcessing), now, limit, workerID, now.Add(lease))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]domain.PaymentIntent, 0)
	for rows.Next() {
		intent, scanErr := scanPaymentIntent(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		result = append(result, intent)
	}
	return result, rows.Err()
}

// ReleaseProcessingPaymentIntentClaim is owner-checked so an old worker cannot
// release a lease that has already expired and been acquired by another worker.
func (r *PostgresRepository) ReleaseProcessingPaymentIntentClaim(paymentIntentID, workerID string) error {
	_, err := r.db.Exec(`UPDATE payment_intents
		SET reconciliation_locked_by=NULL, reconciliation_locked_until=NULL
		WHERE id=$1 AND reconciliation_locked_by=$2`, paymentIntentID, workerID)
	return err
}

// DeferProcessingPaymentIntentReconciliation releases a worker's claim and
// schedules a bounded exponential retry. It deliberately does not increment
// the PaymentIntent business version because only reconciliation metadata
// changes in this operation.
func (r *PostgresRepository) DeferProcessingPaymentIntentReconciliation(paymentIntentID, workerID string, now time.Time) error {
	// Cast the bound time explicitly: otherwise PostgreSQL can resolve the
	// untyped parameter in `$3 + interval` as an interval, making the CASE
	// branches incompatible with the timestamptz ELSE branch.
	result, err := r.db.Exec(`UPDATE payment_intents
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
		paymentIntentID, workerID, now.UTC(), string(domain.StatusProcessing))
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

func (r *PostgresRepository) ListOutboxEvents(limit int) ([]domain.OutboxEvent, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := r.db.Query(`SELECT id, event_type, aggregate_id, payload, status,
		attempts, available_at, COALESCE(locked_by,''), COALESCE(locked_until, 'epoch'::timestamptz),
		created_at, published_at, COALESCE(last_error,'')
		FROM outbox_events ORDER BY created_at, id LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOutboxEvents(rows)
}

func scanOutboxEvents(rows *sql.Rows) ([]domain.OutboxEvent, error) {
	result := make([]domain.OutboxEvent, 0)
	for rows.Next() {
		var event domain.OutboxEvent
		var status string
		var publishedAt sql.NullTime
		if err := rows.Scan(&event.ID, &event.Type, &event.AggregateID, &event.Payload,
			&status, &event.Attempts, &event.AvailableAt, &event.LockedBy,
			&event.LockedUntil, &event.CreatedAt, &publishedAt, &event.LastError); err != nil {
			return nil, err
		}
		event.Status = status
		if publishedAt.Valid {
			event.PublishedAt = &publishedAt.Time
		}
		result = append(result, event)
	}
	return result, rows.Err()
}

func (r *PostgresRepository) ClaimOutboxEvents(workerID string, limit int, lease time.Duration, now time.Time) ([]domain.OutboxEvent, error) {
	if workerID == "" || limit <= 0 || lease <= 0 {
		return nil, ErrConflict
	}
	tx, err := r.db.Begin()
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(`SELECT id, event_type, aggregate_id, payload, status,
		attempts, available_at, COALESCE(locked_by,''), COALESCE(locked_until, 'epoch'::timestamptz),
		created_at, published_at, COALESCE(last_error,'')
		FROM outbox_events
		WHERE (status='pending' AND available_at <= $1)
		   OR (status='processing' AND locked_until <= $1)
		ORDER BY created_at, id LIMIT $2 FOR UPDATE SKIP LOCKED`, now, limit)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	events, scanErr := scanOutboxEvents(rows)
	_ = rows.Close()
	if scanErr != nil {
		_ = tx.Rollback()
		return nil, scanErr
	}
	for i := range events {
		event := &events[i]
		event.Status = domain.OutboxProcessing
		event.Attempts++
		event.LockedBy = workerID
		event.LockedUntil = now.Add(lease)
		if _, err := tx.Exec(`UPDATE outbox_events SET status='processing', attempts=$2,
			locked_by=$3, locked_until=$4 WHERE id=$1`, event.ID, event.Attempts,
			workerID, event.LockedUntil); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return events, nil
}

func (r *PostgresRepository) MarkOutboxEventDelivered(eventID, workerID string, publishedAt time.Time) error {
	result, err := r.db.Exec(`UPDATE outbox_events SET status='delivered', published_at=$3,
		locked_by=NULL, locked_until=NULL, last_error=NULL
		WHERE id=$1 AND status='processing' AND locked_by=$2 AND locked_until > $3`, eventID, workerID, publishedAt)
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

func (r *PostgresRepository) RetryOutboxEvent(eventID, workerID, lastError string, availableAt, now time.Time) error {
	result, err := r.db.Exec(`UPDATE outbox_events SET status='pending', available_at=$4,
		locked_by=NULL, locked_until=NULL, last_error=$3
		WHERE id=$1 AND status='processing' AND locked_by=$2 AND locked_until > $5`, eventID, workerID, lastError, availableAt, now)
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

func (r *PostgresRepository) BeginIdempotency(scope, key, requestHash string) (IdempotencyResult, error) {
	result, err := r.db.Exec(`INSERT INTO idempotency_records (scope, idempotency_key, request_hash, in_progress)
		VALUES ($1,$2,$3,TRUE) ON CONFLICT (scope, idempotency_key) DO NOTHING`, scope, key, requestHash)
	if err != nil {
		return IdempotencyResult{}, err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return IdempotencyResult{}, err
	}
	if inserted == 1 {
		return IdempotencyResult{Decision: IdempotencyReserved}, nil
	}

	var existingHash string
	var inProgress bool
	var statusCode sql.NullInt64
	var contentType sql.NullString
	var body []byte
	err = r.db.QueryRow(`SELECT request_hash, in_progress, status_code, content_type, response_body
		FROM idempotency_records WHERE scope=$1 AND idempotency_key=$2`, scope, key).Scan(
		&existingHash, &inProgress, &statusCode, &contentType, &body)
	if err != nil {
		return IdempotencyResult{}, err
	}
	if existingHash != requestHash {
		return IdempotencyResult{Decision: IdempotencyKeyConflict}, nil
	}
	if inProgress {
		return IdempotencyResult{Decision: IdempotencyInProgress}, nil
	}
	return IdempotencyResult{Decision: IdempotencyReplay, StatusCode: int(statusCode.Int64),
		ContentType: contentType.String, Body: append([]byte(nil), body...)}, nil
}

func (r *PostgresRepository) CompleteIdempotency(scope, key string, statusCode int, contentType string, body []byte) error {
	result, err := r.db.Exec(`UPDATE idempotency_records SET in_progress=FALSE,
		status_code=$3, content_type=$4, response_body=$5, updated_at=NOW()
		WHERE scope=$1 AND idempotency_key=$2 AND in_progress=TRUE`,
		scope, key, statusCode, contentType, body)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *PostgresRepository) AbandonIdempotency(scope, key string) error {
	_, err := r.db.Exec(`DELETE FROM idempotency_records WHERE scope=$1 AND idempotency_key=$2 AND in_progress=TRUE`, scope, key)
	return err
}

func mapSQLError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	// PostgreSQL unique_violation. Avoid binding the repository to a driver
	// error type by checking the SQLSTATE exposed by pgx errors.
	type sqlStater interface{ SQLState() string }
	var state sqlStater
	if errors.As(err, &state) && state.SQLState() == "23505" {
		return &SQLConflictError{SQLState: state.SQLState(), Cause: err}
	}
	return err
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

var _ Repository = (*PostgresRepository)(nil)
var _ IdempotencyRepository = (*PostgresRepository)(nil)
