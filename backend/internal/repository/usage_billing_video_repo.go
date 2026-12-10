package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/shopspring/decimal"
)

func (r *usageBillingRepository) GetVideoCharge(ctx context.Context, requestID string, apiKeyID int64, fingerprint string) (*service.VideoChargeReceipt, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("usage billing repository db is nil")
	}
	return getVideoCharge(ctx, r.db, strings.TrimSpace(requestID), apiKeyID, fingerprint)
}

func getVideoCharge(ctx context.Context, db sqlExecutor, requestID string, apiKeyID int64, fingerprint string) (*service.VideoChargeReceipt, error) {
	var existing string
	var encoded []byte
	// A single statement observes the active or archived key in the same snapshot
	// as its receipt, even when archival runs concurrently.
	err := scanSingleRow(ctx, db, `
		SELECT d.request_fingerprint, r.receipt
		FROM (
			SELECT request_fingerprint, 0 AS priority FROM usage_billing_dedup
			WHERE request_id = $1 AND api_key_id = $2
			UNION ALL
			SELECT request_fingerprint, 1 AS priority FROM usage_billing_dedup_archive
			WHERE request_id = $1 AND api_key_id = $2
			ORDER BY priority LIMIT 1
		) d
		LEFT JOIN usage_billing_video_receipts r ON r.request_id = $1 AND r.api_key_id = $2
	`, []any{requestID, apiKeyID}, &existing, &encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(existing) != strings.TrimSpace(fingerprint) || len(encoded) == 0 {
		return nil, service.ErrUsageBillingRequestConflict
	}
	var receipt service.VideoChargeReceipt
	if err := json.Unmarshal(encoded, &receipt); err != nil {
		return nil, fmt.Errorf("decode video charge receipt: %w", err)
	}
	return &receipt, nil
}

func (r *usageBillingRepository) ApplyVideoCharge(ctx context.Context, charge *service.VideoChargeCommand) (*service.VideoChargeReceipt, bool, error) {
	if r == nil || r.db == nil {
		return nil, false, errors.New("usage billing repository db is nil")
	}
	if charge == nil {
		return nil, false, errors.New("video charge command is nil")
	}
	cmd, log := charge.Billing, charge.Log
	cmd.Normalize()
	if cmd.RequestID == "" {
		return nil, false, service.ErrUsageBillingRequestIDRequired
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	claimed, err := r.claimUsageBillingKey(ctx, tx, &cmd)
	if errors.Is(err, sql.ErrNoRows) {
		// The active claimant can disappear between the INSERT and SELECT if
		// cleanup has archived it. Re-read both tables before failing.
		receipt, lookupErr := getVideoCharge(ctx, tx, cmd.RequestID, cmd.APIKeyID, cmd.RequestFingerprint)
		if receipt != nil || lookupErr != nil {
			return receipt, false, lookupErr
		}
	}
	if err != nil {
		return nil, false, err
	}
	if !claimed {
		receipt, err := getVideoCharge(ctx, tx, cmd.RequestID, cmd.APIKeyID, cmd.RequestFingerprint)
		if receipt == nil && err == nil {
			err = service.ErrUsageBillingRequestConflict
		}
		return receipt, false, err
	}

	if err := validateVideoCharge(&cmd, &log, charge.UnitPrice); err != nil {
		return nil, false, err
	}
	log.RequestID = cmd.RequestID
	log.AccountID = 0
	log.ActualCost = service.QuantizeUsageBillingAmount(log.ActualCost)
	amount := usageBillingAmount(log.ActualCost)

	// Group deletions lock groups first. Match ordinary billing's subscription,
	// user and API key order for the remaining row locks.
	group, err := lockVideoChargeGroup(ctx, tx, *log.GroupID, log.BillingType)
	if err != nil {
		return nil, false, err
	}
	billingType := "balance"
	if log.BillingType == service.BillingTypeSubscription {
		billingType = "subscription"
		if err := applyVideoSubscriptionCharge(ctx, tx, &cmd, group, amount); err != nil {
			return nil, false, err
		}
	}
	if err := applyVideoBalanceCharge(ctx, tx, cmd.UserID, log.BillingType, amount); err != nil {
		return nil, false, err
	}
	if err := applyVideoKeyCharge(ctx, tx, &cmd, group.id, amount); err != nil {
		return nil, false, err
	}

	inserted, err := (&usageLogRepository{}).createSingle(ctx, tx, &log)
	if err != nil {
		return nil, false, err
	}
	if !inserted {
		return nil, false, service.ErrUsageBillingRequestConflict
	}
	receipt := &service.VideoChargeReceipt{
		RequestID: cmd.RequestID, UsageLogID: log.ID, Model: log.Model,
		DurationSeconds: *log.VideoDurationSeconds, Resolution: *log.VideoResolution,
		UnitPrice: charge.UnitPrice, RateMultiplier: log.RateMultiplier,
		ActualCost: log.ActualCost, BillingType: billingType,
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		return nil, false, fmt.Errorf("encode video charge receipt: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO usage_billing_video_receipts (request_id, api_key_id, receipt)
		VALUES ($1, $2, $3::jsonb)
	`, cmd.RequestID, cmd.APIKeyID, string(encoded)); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return receipt, true, nil
}

func validateVideoCharge(cmd *service.UsageBillingCommand, log *service.UsageLog, unitPrice float64) error {
	for _, v := range []float64{unitPrice, log.ActualCost, log.TotalCost, log.RateMultiplier, cmd.BalanceCost, cmd.SubscriptionCost, cmd.APIKeyQuotaCost, cmd.APIKeyRateLimitCost} {
		if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return errors.New("invalid video charge amount")
		}
	}
	if cmd.UserID <= 0 || cmd.APIKeyID <= 0 || log.UserID != cmd.UserID || log.APIKeyID != cmd.APIKeyID || log.GroupID == nil || log.VideoDurationSeconds == nil || *log.VideoDurationSeconds <= 0 || log.VideoResolution == nil || strings.TrimSpace(*log.VideoResolution) == "" || strings.TrimSpace(log.Model) == "" {
		return errors.New("invalid video charge log")
	}
	actual := service.QuantizeUsageBillingAmount(log.ActualCost)
	switch log.BillingType {
	case service.BillingTypeBalance:
		if cmd.BalanceCost == actual && cmd.SubscriptionCost == 0 && cmd.SubscriptionID == nil && log.SubscriptionID == nil {
			return nil
		}
	case service.BillingTypeSubscription:
		if cmd.SubscriptionCost == actual && cmd.BalanceCost == 0 && cmd.SubscriptionID != nil && log.SubscriptionID != nil && *cmd.SubscriptionID == *log.SubscriptionID {
			return nil
		}
	}
	return errors.New("invalid video charge billing leg")
}

type videoChargeGroup struct {
	id                     int64
	daily, weekly, monthly decimal.NullDecimal
}

func lockVideoChargeGroup(ctx context.Context, tx *sql.Tx, groupID int64, billingType int8) (videoChargeGroup, error) {
	group := videoChargeGroup{id: groupID}
	var mode string
	err := tx.QueryRowContext(ctx, `
		SELECT subscription_type, daily_limit_usd, weekly_limit_usd, monthly_limit_usd
		FROM groups WHERE id = $1 AND deleted_at IS NULL AND status = $2 AND platform = $3
		FOR SHARE
	`, groupID, service.StatusActive, service.PlatformOpenAI).Scan(&mode, &group.daily, &group.weekly, &group.monthly)
	if errors.Is(err, sql.ErrNoRows) {
		return group, service.ErrGroupNotFound
	}
	if err != nil {
		return group, err
	}
	if (mode == service.SubscriptionTypeSubscription) != (billingType == service.BillingTypeSubscription) {
		return group, service.ErrSubscriptionInvalid
	}
	return group, nil
}

func applyVideoBalanceCharge(ctx context.Context, tx *sql.Tx, userID int64, billingType int8, amount decimal.Decimal) error {
	var balance decimal.Decimal
	err := tx.QueryRowContext(ctx, `
		SELECT balance FROM users WHERE id = $1 AND deleted_at IS NULL AND status = $2
		FOR NO KEY UPDATE
	`, userID, service.StatusActive).Scan(&balance)
	if errors.Is(err, sql.ErrNoRows) {
		return service.ErrUserNotFound
	}
	if err != nil || billingType != service.BillingTypeBalance || amount.IsZero() {
		return err
	}
	if balance.LessThan(amount) {
		return service.ErrInsufficientBalance
	}
	amountFloat, _ := amount.Float64()
	_, sufficient, err := deductUsageBillingBalance(ctx, tx, userID, amountFloat)
	if err != nil {
		return err
	}
	if !sufficient {
		return service.ErrInsufficientBalance
	}
	return nil
}

func applyVideoSubscriptionCharge(ctx context.Context, tx *sql.Tx, cmd *service.UsageBillingCommand, group videoChargeGroup, amount decimal.Decimal) error {
	var sub service.UserSubscription
	var daily, weekly, monthly decimal.Decimal
	err := tx.QueryRowContext(ctx, `
		SELECT status, starts_at, expires_at, daily_window_start, weekly_window_start, monthly_window_start,
		       daily_usage_usd, weekly_usage_usd, monthly_usage_usd
		FROM user_subscriptions WHERE id = $1 AND user_id = $2 AND group_id = $3 AND deleted_at IS NULL
		FOR NO KEY UPDATE
	`, *cmd.SubscriptionID, cmd.UserID, group.id).Scan(&sub.Status, &sub.StartsAt, &sub.ExpiresAt,
		&sub.DailyWindowStart, &sub.WeeklyWindowStart, &sub.MonthlyWindowStart, &daily, &weekly, &monthly)
	if errors.Is(err, sql.ErrNoRows) {
		return service.ErrSubscriptionNotFound
	}
	if err != nil {
		return err
	}
	now := timezone.Now()
	if sub.Status == service.SubscriptionStatusExpired || !sub.ExpiresAt.After(now) {
		return service.ErrSubscriptionExpired
	}
	if sub.Status != service.SubscriptionStatusActive || sub.StartsAt.After(now) {
		return service.ErrSubscriptionSuspended
	}
	if sub.DailyWindowStart == nil {
		start := timezone.StartOfDay(now)
		sub.DailyWindowStart = &start
	} else if sub.NeedsDailyResetAt(now) {
		start := timezone.StartOfDay(now)
		sub.DailyWindowStart, daily = &start, decimal.Zero
	}
	sub.WeeklyWindowStart, weekly = projectVideoSubscriptionWindow(sub.WeeklyWindowStart, sub.WeeklyResetTime(), now, 7*24*time.Hour, weekly)
	sub.MonthlyWindowStart, monthly = projectVideoSubscriptionWindow(sub.MonthlyWindowStart, sub.MonthlyResetTime(), now, 30*24*time.Hour, monthly)
	if daily = daily.Add(amount); exceedsVideoChargeLimit(daily, group.daily) {
		return service.ErrDailyLimitExceeded
	}
	if weekly = weekly.Add(amount); exceedsVideoChargeLimit(weekly, group.weekly) {
		return service.ErrWeeklyLimitExceeded
	}
	if monthly = monthly.Add(amount); exceedsVideoChargeLimit(monthly, group.monthly) {
		return service.ErrMonthlyLimitExceeded
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE user_subscriptions SET daily_window_start = $2, weekly_window_start = $3, monthly_window_start = $4,
		       daily_usage_usd = $5, weekly_usage_usd = $6, monthly_usage_usd = $7, updated_at = NOW()
		WHERE id = $1
	`, *cmd.SubscriptionID, sub.DailyWindowStart, sub.WeeklyWindowStart, sub.MonthlyWindowStart, daily, weekly, monthly)
	return err
}

func projectVideoSubscriptionWindow(start, next *time.Time, now time.Time, period time.Duration, used decimal.Decimal) (*time.Time, decimal.Decimal) {
	if next == nil {
		return &now, used
	}
	if now.Before(*next) {
		return start, used
	}
	// now is strictly before subscription expiry, so the latest completed
	// window boundary is also strictly before expiry.
	advanced := next.Add(now.Sub(*next) / period * period)
	return &advanced, decimal.Zero
}

func exceedsVideoChargeLimit(projected decimal.Decimal, limit decimal.NullDecimal) bool {
	return limit.Valid && limit.Decimal.IsPositive() && projected.GreaterThan(limit.Decimal)
}

func applyVideoKeyCharge(ctx context.Context, tx *sql.Tx, cmd *service.UsageBillingCommand, groupID int64, amount decimal.Decimal) error {
	var status string
	var expired bool
	var quota, quotaUsed, limit5h, limit1d, limit7d, usage5h, usage1d, usage7d decimal.Decimal
	err := tx.QueryRowContext(ctx, `
		SELECT status, COALESCE(expires_at <= NOW(), false), quota, quota_used,
		       rate_limit_5h, rate_limit_1d, rate_limit_7d,
		       CASE WHEN window_5h_start + INTERVAL '5 hours' > NOW() THEN usage_5h ELSE 0 END,
		       CASE WHEN window_1d_start + INTERVAL '24 hours' > NOW() THEN usage_1d ELSE 0 END,
		       CASE WHEN window_7d_start + INTERVAL '7 days' > NOW() THEN usage_7d ELSE 0 END
		FROM api_keys WHERE id = $1 AND user_id = $2 AND group_id = $3 AND deleted_at IS NULL
		FOR NO KEY UPDATE
	`, cmd.APIKeyID, cmd.UserID, groupID).Scan(&status, &expired, &quota, &quotaUsed,
		&limit5h, &limit1d, &limit7d, &usage5h, &usage1d, &usage7d)
	if errors.Is(err, sql.ErrNoRows) {
		return service.ErrAPIKeyNotFound
	}
	if err != nil {
		return err
	}
	if expired || status == service.StatusAPIKeyExpired {
		return service.ErrAPIKeyExpired
	}
	if status == service.StatusAPIKeyQuotaExhausted || (quota.IsPositive() && quotaUsed.Add(amount).GreaterThan(quota)) {
		return service.ErrAPIKeyQuotaExhausted
	}
	if status != service.StatusAPIKeyActive {
		return service.ErrAPIKeyNotFound
	}
	usage5h, usage1d, usage7d = usage5h.Add(amount), usage1d.Add(amount), usage7d.Add(amount)
	if limit5h.IsPositive() && usage5h.GreaterThan(limit5h) {
		return service.ErrAPIKeyRateLimit5hExceeded
	}
	if limit1d.IsPositive() && usage1d.GreaterThan(limit1d) {
		return service.ErrAPIKeyRateLimit1dExceeded
	}
	if limit7d.IsPositive() && usage7d.GreaterThan(limit7d) {
		return service.ErrAPIKeyRateLimit7dExceeded
	}
	if amount.IsZero() {
		return nil
	}
	// Use live limits to account for a quota or rate limit enabled since the
	// gateway constructed the billing command.
	if quota.IsPositive() {
		amountFloat, _ := amount.Float64()
		if _, err := incrementUsageBillingAPIKeyQuota(ctx, tx, cmd.APIKeyID, amountFloat); err != nil {
			return err
		}
	}
	if limit5h.IsPositive() || limit1d.IsPositive() || limit7d.IsPositive() {
		_, err = tx.ExecContext(ctx, `
			UPDATE api_keys SET usage_5h = $2, usage_1d = $3, usage_7d = $4,
			       window_5h_start = CASE WHEN window_5h_start + INTERVAL '5 hours' > NOW() THEN window_5h_start ELSE NOW() END,
			       window_1d_start = CASE WHEN window_1d_start + INTERVAL '24 hours' > NOW() THEN window_1d_start ELSE date_trunc('day', NOW()) END,
			       window_7d_start = CASE WHEN window_7d_start + INTERVAL '7 days' > NOW() THEN window_7d_start ELSE date_trunc('day', NOW()) END,
			       updated_at = NOW()
			WHERE id = $1
		`, cmd.APIKeyID, usage5h, usage1d, usage7d)
	}
	return err
}
