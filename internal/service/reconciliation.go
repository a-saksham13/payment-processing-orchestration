package service

import (
	"context"
	"fmt"

	"github.com/example/payrail/internal/store"
)

// ReconciliationStats summarizes one bounded reconciliation pass.
type ReconciliationStats struct {
	PaymentsChecked  int `json:"payments_checked"`
	PaymentsResolved int `json:"payments_resolved"`
	PaymentsFailed   int `json:"payments_failed"`
	RefundsChecked   int `json:"refunds_checked"`
	RefundsResolved  int `json:"refunds_resolved"`
	RefundsFailed    int `json:"refunds_failed"`
}

// ReconciliationService coordinates payment and refund reconciliation. The
// underlying services own state transitions and accounting; this type only
// discovers candidates and aggregates the result of one pass.
type ReconciliationService struct {
	repo      store.Repository
	payments  *PaymentService
	financial *FinancialService
}

func NewReconciliationService(repo store.Repository, payments *PaymentService, financial *FinancialService) *ReconciliationService {
	return &ReconciliationService{repo: repo, payments: payments, financial: financial}
}

func (s *ReconciliationService) ReconcileOnce(ctx context.Context, limit int) (ReconciliationStats, error) {
	if err := ctx.Err(); err != nil {
		return ReconciliationStats{}, err
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	stats := ReconciliationStats{}
	var firstErr error

	intents, err := s.repo.ListProcessingPaymentIntents(limit)
	if err != nil {
		return stats, fmt.Errorf("list processing payment intents: %w", err)
	}
	for _, intent := range intents {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		stats.PaymentsChecked++
		resolved, reconcileErr := s.payments.ReconcileProcessingIntent(ctx, intent.ID)
		if reconcileErr != nil {
			stats.PaymentsFailed++
			if firstErr == nil {
				firstErr = fmt.Errorf("reconcile payment intent %s: %w", intent.ID, reconcileErr)
			}
			continue
		}
		if resolved {
			stats.PaymentsResolved++
		}
	}

	refunds, err := s.repo.ListPendingRefunds(limit)
	if err != nil {
		if firstErr == nil {
			firstErr = fmt.Errorf("list pending refunds: %w", err)
		}
		return stats, firstErr
	}
	for _, refund := range refunds {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		stats.RefundsChecked++
		resolved, reconcileErr := s.financial.ReconcilePendingRefund(ctx, refund.ID)
		if reconcileErr != nil {
			stats.RefundsFailed++
			if firstErr == nil {
				firstErr = fmt.Errorf("reconcile refund %s: %w", refund.ID, reconcileErr)
			}
			continue
		}
		if resolved {
			stats.RefundsResolved++
		}
	}
	return stats, firstErr
}
