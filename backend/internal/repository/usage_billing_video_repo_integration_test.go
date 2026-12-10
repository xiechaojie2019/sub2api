//go:build integration

package repository

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func videoChargeFixture(t *testing.T, balance, quota, rate5h float64, subscription bool) (*usageBillingRepository, service.VideoChargeCommand) {
	t.Helper()
	client := testEntClient(t)
	user := mustCreateUser(t, client, &service.User{Email: uuid.NewString() + "@example.com", PasswordHash: "hash", Balance: balance})
	group := &service.Group{Name: "video-" + uuid.NewString(), Platform: service.PlatformOpenAI, RateMultiplier: 1}
	if subscription {
		group.SubscriptionType = service.SubscriptionTypeSubscription
		limit := 2.0
		group.DailyLimitUSD, group.WeeklyLimitUSD, group.MonthlyLimitUSD = &limit, &limit, &limit
	}
	mustCreateGroup(t, client, group)
	key := mustCreateApiKey(t, client, &service.APIKey{
		UserID: user.ID, GroupID: &group.ID, Key: "sk-video-" + uuid.NewString(), Name: "video", Quota: quota, RateLimit5h: rate5h,
	})
	model, resolution, duration := "video-test", "720p", 8
	endpoint, mode := service.VideoChargeEndpoint, string(service.BillingModeVideo)
	cmd := service.VideoChargeCommand{
		UnitPrice: 0.125,
		Billing: service.UsageBillingCommand{
			RequestID: uuid.NewString(), RequestFingerprint: uuid.NewString(), UserID: user.ID, APIKeyID: key.ID,
			Model: model, BillingType: service.BillingTypeBalance, BalanceCost: 1, APIKeyQuotaCost: 1, APIKeyRateLimitCost: 1,
		},
		Log: service.UsageLog{
			UserID: user.ID, APIKeyID: key.ID, GroupID: &group.ID, Model: model,
			VideoCount: 1, VideoResolution: &resolution, VideoDurationSeconds: &duration,
			InboundEndpoint: &endpoint, BillingMode: &mode, BillingType: service.BillingTypeBalance,
			RequestType: service.RequestTypeSync, RateMultiplier: 1, ActualCost: 1, TotalCost: 1,
		},
	}
	if subscription {
		now := time.Now()
		sub := mustCreateSubscription(t, client, &service.UserSubscription{
			UserID: user.ID, GroupID: group.ID, StartsAt: now.Add(-40 * 24 * time.Hour), ExpiresAt: now.Add(30 * 24 * time.Hour),
		})
		cmd.Billing.BalanceCost, cmd.Billing.SubscriptionCost = 0, 1
		cmd.Billing.BillingType, cmd.Log.BillingType = service.BillingTypeSubscription, service.BillingTypeSubscription
		cmd.Billing.SubscriptionID, cmd.Log.SubscriptionID = &sub.ID, &sub.ID
	}
	return &usageBillingRepository{db: integrationDB}, cmd
}

func TestVideoChargeRepositoryReplaySurvivesArchival(t *testing.T) {
	ctx := context.Background()
	repo, cmd := videoChargeFixture(t, 1, 1, 1, false)
	id, key, fingerprint := cmd.Billing.RequestID, cmd.Billing.APIKeyID, cmd.Billing.RequestFingerprint
	lookup, err := repo.GetVideoCharge(ctx, id, key, fingerprint)
	require.NoError(t, err)
	require.Nil(t, lookup)

	// Two concurrent applications of the same key must produce one charge and
	// return the same receipt to both callers.
	type result struct {
		receipt *service.VideoChargeReceipt
		applied bool
		err     error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			receipt, applied, err := repo.ApplyVideoCharge(ctx, &cmd)
			results <- result{receipt, applied, err}
		}()
	}
	first, second := <-results, <-results
	require.NoError(t, first.err)
	require.NoError(t, second.err)
	require.NotEqual(t, first.applied, second.applied)
	require.Equal(t, first.receipt, second.receipt)
	receipt := first.receipt
	require.Positive(t, receipt.UsageLogID)
	require.Equal(t, &service.VideoChargeReceipt{
		RequestID: id, UsageLogID: receipt.UsageLogID, Model: cmd.Log.Model, DurationSeconds: 8,
		Resolution: "720p", UnitPrice: cmd.UnitPrice, RateMultiplier: 1, ActualCost: 1, BillingType: "balance",
	}, receipt)

	var accountID sql.NullInt64
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT account_id FROM usage_logs WHERE id = $1`, receipt.UsageLogID).Scan(&accountID))
	require.False(t, accountID.Valid)
	logs := NewUsageLogRepository(testEntClient(t), integrationDB)
	logged, err := logs.GetByID(ctx, receipt.UsageLogID)
	require.NoError(t, err)
	require.Zero(t, logged.AccountID)
	require.Equal(t, service.VideoChargeEndpoint, *logged.InboundEndpoint)
	listed, _, err := logs.ListByUser(ctx, cmd.Log.UserID, pagination.PaginationParams{Page: 1, PageSize: 10})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Zero(t, listed[0].AccountID)

	var balance, quotaUsed, usage5h float64
	var status string
	require.NoError(t, integrationDB.QueryRowContext(ctx, `
		SELECT u.balance, k.quota_used, k.usage_5h, k.status FROM users u JOIN api_keys k ON k.user_id = u.id WHERE k.id = $1
	`, key).Scan(&balance, &quotaUsed, &usage5h, &status))
	require.Zero(t, balance)
	require.Equal(t, 1.0, quotaUsed)
	require.Equal(t, 1.0, usage5h)
	require.Equal(t, service.StatusAPIKeyQuotaExhausted, status)

	cutoff := time.Now().AddDate(0, 0, -300)
	_, err = integrationDB.ExecContext(ctx, `UPDATE usage_billing_dedup SET created_at = $3 WHERE request_id = $1 AND api_key_id = $2`, id, key, cutoff.Add(-time.Hour))
	require.NoError(t, err)
	agg := &dashboardAggregationRepository{sql: integrationDB}
	require.NoError(t, agg.CleanupUsageBillingDedup(ctx, cutoff))
	_, err = integrationDB.ExecContext(ctx, `DELETE FROM usage_logs WHERE id = $1`, receipt.UsageLogID)
	require.NoError(t, err)
	lookup, err = repo.GetVideoCharge(ctx, id, key, fingerprint)
	require.NoError(t, err)
	require.Equal(t, receipt, lookup)
	cmd.UnitPrice = 123
	replayed, applied, err := repo.ApplyVideoCharge(ctx, &cmd)
	require.NoError(t, err)
	require.False(t, applied)
	require.Equal(t, receipt, replayed)
	_, err = repo.GetVideoCharge(ctx, id, key, "different-fingerprint")
	require.ErrorIs(t, err, service.ErrUsageBillingRequestConflict)
	cmd.Billing.RequestFingerprint = "different-fingerprint"
	_, applied, err = repo.ApplyVideoCharge(ctx, &cmd)
	require.ErrorIs(t, err, service.ErrUsageBillingRequestConflict)
	require.False(t, applied)
}

func TestVideoChargeRepositoryStrictLimitsRollBack(t *testing.T) {
	cases := []struct {
		name                 string
		balance, quota, rate float64
		wantErr              error
	}{
		{"balance", 0.5, 10, 10, service.ErrInsufficientBalance},
		{"key_quota", 5, 0.5, 10, service.ErrAPIKeyQuotaExhausted},
		{"key_rate", 5, 10, 0.5, service.ErrAPIKeyRateLimit5hExceeded},
	}
	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, cmd := videoChargeFixture(t, tc.balance, tc.quota, tc.rate, false)
			receipt, applied, err := repo.ApplyVideoCharge(ctx, &cmd)
			require.ErrorIs(t, err, tc.wantErr)
			require.False(t, applied)
			require.Nil(t, receipt)
			lookup, err := repo.GetVideoCharge(ctx, cmd.Billing.RequestID, cmd.Billing.APIKeyID, cmd.Billing.RequestFingerprint)
			require.NoError(t, err)
			require.Nil(t, lookup)
			var balance, quotaUsed, usage float64
			var logs int
			require.NoError(t, integrationDB.QueryRowContext(ctx, `
				SELECT u.balance, k.quota_used, k.usage_5h, (SELECT COUNT(*) FROM usage_logs WHERE api_key_id = k.id)
				FROM users u JOIN api_keys k ON k.user_id = u.id WHERE k.id = $1
			`, cmd.Billing.APIKeyID).Scan(&balance, &quotaUsed, &usage, &logs))
			require.Equal(t, tc.balance, balance)
			require.Zero(t, quotaUsed)
			require.Zero(t, usage)
			require.Zero(t, logs)
		})
	}
}

func TestVideoChargeRepositoryLogInsertFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	repo, cmd := videoChargeFixture(t, 5, 5, 5, false)
	bad := cmd
	bad.Log.Model = strings.Repeat("x", 101)
	_, applied, err := repo.ApplyVideoCharge(ctx, &bad)
	require.ErrorContains(t, err, "value too long")
	require.False(t, applied)
	lookup, err := repo.GetVideoCharge(ctx, cmd.Billing.RequestID, cmd.Billing.APIKeyID, cmd.Billing.RequestFingerprint)
	require.NoError(t, err)
	require.Nil(t, lookup)

	var balance, quotaUsed, usage float64
	var logs int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `
		SELECT u.balance, k.quota_used, k.usage_5h, (SELECT COUNT(*) FROM usage_logs WHERE api_key_id = k.id)
		FROM users u JOIN api_keys k ON k.user_id = u.id WHERE k.id = $1
	`, cmd.Billing.APIKeyID).Scan(&balance, &quotaUsed, &usage, &logs))
	require.Equal(t, 5.0, balance)
	require.Zero(t, quotaUsed)
	require.Zero(t, usage)
	require.Zero(t, logs)

	receipt, applied, err := repo.ApplyVideoCharge(ctx, &cmd)
	require.NoError(t, err)
	require.True(t, applied)
	require.Positive(t, receipt.UsageLogID)
}

func TestVideoChargeRepositoryStrictSubscriptionWindows(t *testing.T) {
	ctx := context.Background()
	repo, cmd := videoChargeFixture(t, 5, 5, 5, true)
	subID := *cmd.Billing.SubscriptionID
	_, err := integrationDB.ExecContext(ctx, `
		UPDATE user_subscriptions SET daily_usage_usd = 2, weekly_usage_usd = 2, monthly_usage_usd = 2,
			daily_window_start = NOW(), weekly_window_start = NOW() - INTERVAL '9 days',
			monthly_window_start = NOW() - INTERVAL '35 days'
		WHERE id = $1
	`, subID)
	require.NoError(t, err)
	_, applied, err := repo.ApplyVideoCharge(ctx, &cmd)
	require.ErrorIs(t, err, service.ErrDailyLimitExceeded)
	require.False(t, applied)

	_, err = integrationDB.ExecContext(ctx, `UPDATE user_subscriptions SET daily_window_start = NOW() - INTERVAL '2 days' WHERE id = $1`, subID)
	require.NoError(t, err)
	receipt, applied, err := repo.ApplyVideoCharge(ctx, &cmd)
	require.NoError(t, err)
	require.True(t, applied)
	require.Equal(t, "subscription", receipt.BillingType)
	var balance, daily, weekly, monthly float64
	require.NoError(t, integrationDB.QueryRowContext(ctx, `
		SELECT u.balance, s.daily_usage_usd, s.weekly_usage_usd, s.monthly_usage_usd
		FROM users u JOIN user_subscriptions s ON s.user_id = u.id WHERE s.id = $1
	`, subID).Scan(&balance, &daily, &weekly, &monthly))
	require.Equal(t, 5.0, balance)
	require.Equal(t, 1.0, daily)
	require.Equal(t, 1.0, weekly)
	require.Equal(t, 1.0, monthly)
}
