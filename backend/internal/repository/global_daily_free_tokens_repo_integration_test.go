//go:build integration

package repository

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func globalFreeTokenFixture(t *testing.T) (*usageBillingRepository, service.UsageBillingCommand) {
	t.Helper()
	client := testEntClient(t)
	user := mustCreateUser(t, client, &service.User{Email: uuid.NewString() + "@example.com", PasswordHash: "hash", Balance: 10})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "sk-global-free-" + uuid.NewString(), Name: "global-free", Quota: 100, RateLimit5h: 100})
	account := mustCreateAccount(t, client, &service.Account{
		Name: "global-free-" + uuid.NewString(), Type: service.AccountTypeAPIKey,
		Extra: map[string]any{"quota_limit": 100.0},
	})
	const model = "global-free-model"
	cmd := service.UsageBillingCommand{
		RequestID: uuid.NewString(), UserID: user.ID, APIKeyID: key.ID,
		AccountID: account.ID, AccountType: account.Type, Model: model, InputTokens: 8,
		BalanceCost: 4, APIKeyQuotaCost: 4, APIKeyRateLimitCost: 4, AccountQuotaCost: 6,
		GlobalFreeTokens: &service.GlobalFreeTokenCharge{
			Model: model, Day: "2026-12-16", Limit: 10, Tokens: 8, ActualCost: 4,
			UsageLog: &service.UsageLog{
				UserID: user.ID, APIKeyID: key.ID, AccountID: account.ID, Model: model,
				InputTokens: 8, InputCost: 5, TotalCost: 5, ActualCost: 4, RateMultiplier: 0.8,
			},
		},
	}
	return &usageBillingRepository{db: integrationDB}, cmd
}

func TestGlobalDailyFreeTokensConcurrentCapAndIdempotency(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	repo, first := globalFreeTokenFixture(t)
	secondKey := mustCreateApiKey(t, testEntClient(t), &service.APIKey{
		UserID: first.UserID, Key: "sk-global-free-" + uuid.NewString(), Name: "global-free-second", Quota: 100, RateLimit5h: 100,
	})
	second := first
	second.RequestID, second.APIKeyID = uuid.NewString(), secondKey.ID
	secondCharge, secondLog := *first.GlobalFreeTokens, *first.GlobalFreeTokens.UsageLog
	secondLog.APIKeyID = second.APIKeyID
	secondCharge.UsageLog, second.GlobalFreeTokens = &secondLog, &secondCharge

	type outcome struct {
		result *service.UsageBillingApplyResult
		err    error
	}
	start, outcomes := make(chan struct{}), make(chan outcome, 3)
	for _, cmd := range []*service.UsageBillingCommand{&first, &second, &first} {
		go func() {
			<-start
			result, err := repo.Apply(ctx, cmd)
			outcomes <- outcome{result: result, err: err}
		}()
	}
	close(start)
	var applied []service.GlobalFreeTokenResult
	for range 3 {
		out := <-outcomes
		require.NoError(t, out.err)
		require.NotNil(t, out.result)
		if out.result.Applied {
			require.NotNil(t, out.result.GlobalFreeTokens)
			applied = append(applied, *out.result.GlobalFreeTokens)
		} else {
			require.Nil(t, out.result.GlobalFreeTokens)
		}
	}
	require.ElementsMatch(t, []service.GlobalFreeTokenResult{
		{FreeTokens: 8, ActualCost: 0}, {FreeTokens: 2, ActualCost: 3},
	}, applied)
	charge := first.GlobalFreeTokens
	used, err := repo.GetGlobalDailyFreeTokenUsage(ctx, first.UserID, charge.Model, charge.Day)
	require.NoError(t, err)
	require.EqualValues(t, 10, used)
	for _, lookup := range []struct {
		userID     int64
		model, day string
	}{
		{first.UserID, strings.ToUpper(charge.Model), charge.Day},
		{first.UserID, charge.Model + " ", charge.Day},
		{first.UserID, charge.Model, "2026-12-17"},
		{0, charge.Model, charge.Day},
	} {
		used, err := repo.GetGlobalDailyFreeTokenUsage(ctx, lookup.userID, lookup.model, lookup.day)
		require.NoError(t, err)
		require.Zero(t, used)
	}

	var balance, quota, rate, actual, total, inputCost, accountQuota float64
	var logCount, tokenCount int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT balance FROM users WHERE id = $1`, first.UserID).Scan(&balance))
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT SUM(quota_used), SUM(usage_5h) FROM api_keys WHERE user_id = $1`, first.UserID).Scan(&quota, &rate))
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT COUNT(*), SUM(input_tokens), SUM(actual_cost), SUM(total_cost), SUM(input_cost) FROM usage_logs WHERE user_id = $1`, first.UserID).Scan(&logCount, &tokenCount, &actual, &total, &inputCost))
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT (extra->>'quota_used')::numeric FROM accounts WHERE id = $1`, first.AccountID).Scan(&accountQuota))
	require.Equal(t, 7.0, balance)
	require.Equal(t, 3.0, quota)
	require.Equal(t, 3.0, rate)
	require.Equal(t, 12.0, accountQuota)
	require.Equal(t, 2, logCount)
	require.Equal(t, 16, tokenCount)
	require.Equal(t, 3.0, actual)
	require.Equal(t, 10.0, total)
	require.Equal(t, 10.0, inputCost)
}

func TestGlobalDailyFreeTokensUsageLogFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	repo, cmd := globalFreeTokenFixture(t)
	cmd.RequestID = " " + cmd.RequestID + " "
	cmd.GlobalFreeTokens.Limit = 2
	log := cmd.GlobalFreeTokens.UsageLog
	validModel := log.Model
	log.Model = strings.Repeat("x", 101)
	beforeCmd, beforeLog := cmd, *log

	result, err := repo.Apply(ctx, &cmd)
	require.ErrorContains(t, err, "value too long")
	require.Nil(t, result)
	require.Equal(t, beforeCmd, cmd)
	require.Equal(t, beforeLog, *log)

	used, err := repo.GetGlobalDailyFreeTokenUsage(ctx, cmd.UserID, cmd.GlobalFreeTokens.Model, cmd.GlobalFreeTokens.Day)
	require.NoError(t, err)
	require.Zero(t, used)
	var balance, quota, rate, accountQuota float64
	var dedupCount, logCount, counterCount int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `
		SELECT u.balance, k.quota_used, k.usage_5h,
		       (SELECT COUNT(*) FROM usage_billing_dedup WHERE api_key_id = k.id),
		       (SELECT COUNT(*) FROM usage_logs WHERE api_key_id = k.id),
		       (SELECT COUNT(*) FROM global_daily_free_token_usage WHERE user_id = u.id),
		       (SELECT COALESCE((extra->>'quota_used')::numeric, 0) FROM accounts WHERE id = $2)
		FROM users u JOIN api_keys k ON k.user_id = u.id WHERE k.id = $1
	`, cmd.APIKeyID, cmd.AccountID).Scan(&balance, &quota, &rate, &dedupCount, &logCount, &counterCount, &accountQuota))
	require.Equal(t, 10.0, balance)
	require.Zero(t, quota)
	require.Zero(t, rate)
	require.Zero(t, accountQuota)
	require.Zero(t, dedupCount)
	require.Zero(t, logCount)
	require.Zero(t, counterCount)

	log.Model = validModel
	beforeLog = *log
	result, err = repo.Apply(ctx, &cmd)
	require.NoError(t, err)
	require.True(t, result.Applied)
	require.Equal(t, &service.GlobalFreeTokenResult{FreeTokens: 2, ActualCost: 3}, result.GlobalFreeTokens)
	require.Equal(t, beforeCmd, cmd)
	require.Equal(t, beforeLog, *log)
	var loggedCost float64
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT actual_cost FROM usage_logs WHERE request_id = $1 AND api_key_id = $2`, strings.TrimSpace(cmd.RequestID), cmd.APIKeyID).Scan(&loggedCost))
	require.Equal(t, 3.0, loggedCost)
}

func TestGlobalDailyFreeTokensProratesBeforeRounding(t *testing.T) {
	ctx := context.Background()
	repo, cmd := globalFreeTokenFixture(t)
	client := testEntClient(t)
	group := mustCreateGroup(t, client, &service.Group{
		Name: "global-free-sub-" + uuid.NewString(), Platform: service.PlatformOpenAI, SubscriptionType: service.SubscriptionTypeSubscription,
	})
	sub := mustCreateSubscription(t, client, &service.UserSubscription{UserID: cmd.UserID, GroupID: group.ID})
	cmd.BillingType, cmd.SubscriptionID = service.BillingTypeSubscription, &sub.ID
	cmd.BalanceCost = 0
	const rawActualCost = 0.000000015
	cmd.SubscriptionCost, cmd.APIKeyQuotaCost, cmd.APIKeyRateLimitCost = rawActualCost, rawActualCost, rawActualCost
	cmd.Normalize()
	require.Equal(t, 0.00000002, cmd.SubscriptionCost)
	charge := cmd.GlobalFreeTokens
	charge.Limit, charge.Tokens, charge.ActualCost = 2, 8, rawActualCost
	log := charge.UsageLog
	log.BillingType, log.SubscriptionID, log.GroupID = cmd.BillingType, &sub.ID, &group.ID
	log.ActualCost = rawActualCost

	_, err := repo.ApplyBatch(ctx, []*service.UsageBillingCommand{&cmd})
	require.ErrorContains(t, err, "free token settlements require individual billing")
	result, err := repo.Apply(ctx, &cmd)
	require.NoError(t, err)
	require.True(t, result.Applied)
	const wantCost = 0.00000001
	require.Equal(t, &service.GlobalFreeTokenResult{FreeTokens: 2, ActualCost: wantCost}, result.GlobalFreeTokens)
	require.Nil(t, result.NewBalance)
	var daily, weekly, monthly, quota, rate, actual float64
	require.NoError(t, integrationDB.QueryRowContext(ctx, `
		SELECT s.daily_usage_usd, s.weekly_usage_usd, s.monthly_usage_usd, k.quota_used, k.usage_5h, l.actual_cost
		FROM usage_logs l JOIN user_subscriptions s ON s.id = l.subscription_id JOIN api_keys k ON k.id = l.api_key_id
		WHERE l.request_id = $1 AND l.api_key_id = $2
	`, cmd.RequestID, cmd.APIKeyID).Scan(&daily, &weekly, &monthly, &quota, &rate, &actual))
	require.Equal(t, []float64{wantCost, wantCost, wantCost, wantCost, wantCost, wantCost}, []float64{daily, weekly, monthly, quota, rate, actual})
}
