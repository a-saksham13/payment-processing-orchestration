package service

import (
	"context"
	"fmt"
	"time"

	"github.com/example/payrail/internal/domain"
	"github.com/example/payrail/internal/store"
)

const (
	reconciliationLeaseDuration = 2 * time.Minute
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

	workerID := newID("recon")
	intents, err := s.repo.ClaimProcessingPaymentIntents(workerID, limit, reconciliationLeaseDuration, time.Now().UTC())
	if err != nil {
		return stats, fmt.Errorf("claim processing payment intents: %w", err)
	}
	for index, intent := range intents {
		if err := ctx.Err(); err != nil {
			for _, remaining := range intents[index:] {
				_ = s.repo.ReleaseProcessingPaymentIntentClaim(remaining.ID, workerID)
			}
			return stats, err
		}
		stats.PaymentsChecked++
		resolved, reconcileErr := s.payments.ReconcileProcessingIntent(ctx, intent.ID)
		if reconcileErr != nil {
			stats.PaymentsFailed++
			if firstErr == nil {
				firstErr = fmt.Errorf("reconcile payment intent %s: %w", intent.ID, reconcileErr)
			}
		}

		// Both failures and non-authoritative results are deferred. Keeping the
		// claim until this atomic update prevents the same worker or another
		// instance from immediately retrying a hot record.
		if reconcileErr != nil || !resolved {
			deferErr := s.repo.DeferProcessingPaymentIntentReconciliation(intent.ID, workerID, time.Now().UTC())
			if deferErr != nil {
				_ = s.repo.ReleaseProcessingPaymentIntentClaim(intent.ID, workerID)
				if firstErr == nil {
					firstErr = fmt.Errorf("defer reconciliation for payment intent %s: %w", intent.ID, deferErr)
				} else {
					firstErr = fmt.Errorf("%w; defer reconciliation for payment intent %s: %v", firstErr, intent.ID, deferErr)
				}
			}
		} else {
			if err := s.repo.ReleaseProcessingPaymentIntentClaim(intent.ID, workerID); err != nil && firstErr == nil {
				firstErr = fmt.Errorf("release reconciliation claim for payment intent %s: %w", intent.ID, err)
			}
			stats.PaymentsResolved++
		}
	}

	refundWorkerID := workerID + "_refunds"
	refunds, err := s.repo.ClaimPendingRefunds(refundWorkerID, limit, reconciliationLeaseDuration, time.Now().UTC())
	if err != nil {
		if firstErr == nil {
			firstErr = fmt.Errorf("claim pending refunds: %w", err)
		}
		return stats, firstErr
	}
	for index, refund := range refunds {
		if err := ctx.Err(); err != nil {
			for _, remaining := range refunds[index:] {
				_ = s.repo.ReleasePendingRefundClaim(remaining.ID, refundWorkerID)
			}
			return stats, err
		}
		stats.RefundsChecked++
		resolved, reconcileErr := s.financial.ReconcilePendingRefund(ctx, refund.ID)
		if reconcileErr != nil {
			deferErr := s.repo.DeferPendingRefundReconciliation(refund.ID, refundWorkerID, time.Now().UTC())
			// The API may have completed the same refund while this worker was
			// looking it up. Check the durable state whether or not deferral itself
			// succeeded: a completed refund is a resolved race, not a worker error.
			latest, getErr := s.repo.GetRefund(refund.ID)
			if getErr == nil && latest.Status == domain.RefundSucceeded {
				stats.RefundsResolved++
				continue
			}
			stats.RefundsFailed++
			if deferErr != nil {
				_ = s.repo.ReleasePendingRefundClaim(refund.ID, refundWorkerID)
				if firstErr == nil {
					firstErr = fmt.Errorf("defer reconciliation for refund %s after %v: %w", refund.ID, reconcileErr, deferErr)
				}
			} else if firstErr == nil {
				firstErr = fmt.Errorf("reconcile refund %s: %w", refund.ID, reconcileErr)
			}
			continue
		}
		if resolved {
			stats.RefundsResolved++
		}
		if releaseErr := s.repo.ReleasePendingRefundClaim(refund.ID, refundWorkerID); releaseErr != nil && firstErr == nil {
			firstErr = fmt.Errorf("release reconciliation claim for refund %s: %w", refund.ID, releaseErr)
		}
	}
	return stats, firstErr
}
