package worker

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/example/payrail/internal/observability"
	"github.com/example/payrail/internal/service"
)

type ReconciliationApplication interface {
	ReconcileOnce(ctx context.Context, limit int) (service.ReconciliationStats, error)
}

type ReconciliationConfig struct {
	PollInterval time.Duration
	BatchSize    int
}

func DefaultReconciliationConfig() ReconciliationConfig {
	return ReconciliationConfig{PollInterval: 5 * time.Second, BatchSize: 100}
}

type ReconciliationRunner struct {
	app     ReconciliationApplication
	config  ReconciliationConfig
	logger  *slog.Logger
	metrics *observability.Metrics
}

func NewReconciliationRunner(app ReconciliationApplication, config ReconciliationConfig, logger *slog.Logger, metrics *observability.Metrics) (*ReconciliationRunner, error) {
	if app == nil || config.PollInterval <= 0 || config.BatchSize <= 0 {
		return nil, fmt.Errorf("invalid reconciliation worker configuration")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &ReconciliationRunner{app: app, config: config, logger: logger, metrics: metrics}, nil
}

func (r *ReconciliationRunner) Run(ctx context.Context) {
	ticker := time.NewTicker(r.config.PollInterval)
	defer ticker.Stop()
	for {
		r.RunOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *ReconciliationRunner) RunOnce(ctx context.Context) (service.ReconciliationStats, error) {
	stats, err := r.app.ReconcileOnce(ctx, r.config.BatchSize)
	if r.metrics != nil {
		r.metrics.RecordReconciliationRun()
		for i := 0; i < stats.PaymentsResolved; i++ {
			r.metrics.RecordReconciliation("payment", "resolved")
		}
		for i := stats.PaymentsResolved; i < stats.PaymentsChecked-stats.PaymentsFailed; i++ {
			r.metrics.RecordReconciliation("payment", "unresolved")
		}
		for i := 0; i < stats.PaymentsFailed; i++ {
			r.metrics.RecordReconciliation("payment", "error")
		}
		for i := 0; i < stats.RefundsResolved; i++ {
			r.metrics.RecordReconciliation("refund", "resolved")
		}
		for i := stats.RefundsResolved; i < stats.RefundsChecked-stats.RefundsFailed; i++ {
			r.metrics.RecordReconciliation("refund", "unresolved")
		}
		for i := 0; i < stats.RefundsFailed; i++ {
			r.metrics.RecordReconciliation("refund", "error")
		}
		if err != nil {
			r.metrics.RecordWorkerError("reconciliation")
		}
	}
	if err != nil {
		r.logger.Error("reconciliation pass failed", "error", err,
			"payments_checked", stats.PaymentsChecked, "refunds_checked", stats.RefundsChecked)
		return stats, err
	}
	if stats.PaymentsChecked > 0 || stats.RefundsChecked > 0 {
		r.logger.Info("reconciliation pass completed",
			"payments_checked", stats.PaymentsChecked,
			"payments_resolved", stats.PaymentsResolved,
			"refunds_checked", stats.RefundsChecked,
			"refunds_resolved", stats.RefundsResolved,
			"payments_failed", stats.PaymentsFailed,
			"refunds_failed", stats.RefundsFailed)
	}
	return stats, nil
}
