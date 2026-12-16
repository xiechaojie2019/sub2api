package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func dailyFreePricingForTest() ChannelModelPricing {
	return ChannelModelPricing{
		Platform: PlatformOpenAI, Models: []string{"free", "free-alias"}, BillingMode: BillingModeToken,
		DailyFreeTokens: 100_000_000, FreeTokenRequestLimit: 128_000,
	}
}

func TestDailyFreeTokensPricingRequiresExclusiveBalanceGroup(t *testing.T) {
	pricing := dailyFreePricingForTest()
	require.NoError(t, validateDailyFreeTokenPricing(PlatformOpenAI, SubscriptionTypeStandard, true, []ChannelModelPricing{pricing}))
	require.Error(t, validateDailyFreeTokenPricing(PlatformOpenAI, SubscriptionTypeStandard, false, []ChannelModelPricing{pricing}))
	require.Error(t, validateDailyFreeTokenPricing(PlatformOpenAI, SubscriptionTypeSubscription, true, []ChannelModelPricing{pricing}))
	require.Error(t, validateDailyFreeTokenPricing(PlatformOpenAI, SubscriptionTypeStandard, true, []ChannelModelPricing{pricing, pricing}))
	pricing.Models = []string{"free*"}
	require.Error(t, validateDailyFreeTokenPricing(PlatformOpenAI, SubscriptionTypeStandard, true, []ChannelModelPricing{pricing}))
}

func TestDailyFreeTokensWindowChangesAtBeijingMidnight(t *testing.T) {
	boundary := time.Date(2026, 12, 15, 16, 0, 0, 0, time.UTC)
	day, reset := dailyFreeTokenWindow(boundary.Add(-time.Nanosecond))
	require.Equal(t, "2026-12-15", day)
	require.True(t, boundary.Equal(reset))
	day, reset = dailyFreeTokenWindow(boundary)
	require.Equal(t, "2026-12-16", day)
	require.True(t, boundary.AddDate(0, 0, 1).Equal(reset))
}

type dailyFreeTokenRepoStub struct {
	UsageBillingRepository
	holds     []DailyFreeTokenReservation
	released  []string
	available int64
	accepted  bool
}

func (r *dailyFreeTokenRepoStub) ReserveDailyFreeTokens(_ context.Context, hold DailyFreeTokenReservation) (int64, bool, error) {
	r.holds = append(r.holds, hold)
	return r.available, r.accepted, nil
}

func (r *dailyFreeTokenRepoStub) ReleaseDailyFreeTokens(_ context.Context, id string, _ int64) error {
	r.released = append(r.released, id)
	return nil
}

func TestDailyFreeTokensAttemptUsesSharedUserQuotaAndSettlesActualTokens(t *testing.T) {
	repo := &dailyFreeTokenRepoStub{accepted: true}
	svc := &OpenAIGatewayService{usageBillingRepo: repo}
	key := &APIKey{ID: 8, UserID: 25, User: &User{ID: 25}, Group: &Group{
		ID: 3, IsExclusive: true, Platform: PlatformOpenAI, SubscriptionType: SubscriptionTypeStandard,
		ModelPricing: []ChannelModelPricing{dailyFreePricingForTest()},
	}}
	_, err := svc.BeginDailyFreeTokenAttempt(t.Context(), key, "paid-model")
	require.NoError(t, err)
	require.Empty(t, repo.holds)

	first, err := svc.BeginDailyFreeTokenAttempt(t.Context(), key, "free")
	require.NoError(t, err)
	dailyFreeAttemptFromContext(first).uncertain = true
	result := &OpenAIForwardResult{Usage: OpenAIUsage{InputTokens: 100, OutputTokens: 40, CacheReadInputTokens: 60}}
	svc.FinishDailyFreeTokenAttempt(first, result, nil)
	require.Equal(t, &DailyFreeTokenSettlement{ReservationID: repo.holds[0].ID, ActualTokens: 140}, result.DailyFreeTokens)
	require.Empty(t, repo.released)

	secondKey := *key
	secondKey.ID++
	second, err := svc.BeginDailyFreeTokenAttempt(t.Context(), &secondKey, "FREE-ALIAS")
	require.NoError(t, err)
	require.Equal(t, repo.holds[0].UserID, repo.holds[1].UserID)
	require.Equal(t, repo.holds[0].GroupID, repo.holds[1].GroupID)
	require.NotEqual(t, repo.holds[0].ID, repo.holds[1].ID)
	svc.FinishDailyFreeTokenAttempt(second, nil, errors.New("request rejected before sending"))
	require.Equal(t, []string{repo.holds[1].ID}, repo.released)

	third, err := svc.BeginDailyFreeTokenAttempt(t.Context(), key, "free")
	require.NoError(t, err)
	dailyFreeAttemptFromContext(third).uncertain = true
	partial := &OpenAIForwardResult{Usage: OpenAIUsage{InputTokens: 7}, ClientDisconnect: true}
	svc.FinishDailyFreeTokenAttempt(third, partial, errors.New("truncated stream"))
	require.Equal(t, &DailyFreeTokenSettlement{ReservationID: repo.holds[2].ID}, partial.DailyFreeTokens)
	require.Len(t, repo.released, 1)

	repo.accepted = false
	repo.available = 512
	_, err = svc.BeginDailyFreeTokenAttempt(t.Context(), &secondKey, "free")
	var quotaErr *DailyFreeTokenQuotaError
	require.ErrorAs(t, err, &quotaErr)
	require.EqualValues(t, 512, quotaErr.Remaining)
	require.False(t, quotaErr.ResetsAt.IsZero())

	svc.cfg = &config.Config{RunMode: config.RunModeSimple}
	_, err = svc.BeginDailyFreeTokenAttempt(t.Context(), &secondKey, "free")
	require.ErrorIs(t, err, ErrBillingServiceUnavailable)
	require.Len(t, repo.holds, 4)
}

func TestDailyFreeTokenBillingKeepsCostAndWaivesBalance(t *testing.T) {
	usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
	billingRepo := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{Applied: true}}
	svc := newOpenAIRecordUsageServiceWithBillingRepoForTest(usageRepo, billingRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	apiKey := &APIKey{ID: 8, Quota: 100, UserID: 25, User: &User{ID: 25}}
	account := &Account{ID: 11, Type: AccountTypeAPIKey, Platform: PlatformOpenAI}
	input := &OpenAIRecordUsageInput{
		Result: &OpenAIForwardResult{RequestID: "resp-paid", Model: "gpt-5", Usage: OpenAIUsage{InputTokens: 100, OutputTokens: 40}},
		APIKey: apiKey, User: apiKey.User, Account: account,
	}
	require.NoError(t, svc.RecordUsage(t.Context(), input))
	require.Positive(t, usageRepo.lastLog.TotalCost)
	require.Positive(t, billingRepo.lastCmd.BalanceCost)
	paidCost := usageRepo.lastLog.TotalCost

	hold := &dailyFreeTokenAttempt{hold: DailyFreeTokenReservation{ID: "daily-free:test", Tokens: 200}}
	ctx := context.WithValue(t.Context(), dailyFreeTokenAttemptKey{}, hold)
	input.Result.DailyFreeTokens = DailyFreeTokensForTerminalUsage(ctx, 100, 40)
	require.NoError(t, svc.RecordUsage(t.Context(), input))
	require.Equal(t, hold.hold.ID, billingRepo.lastCmd.RequestID)
	require.EqualValues(t, 140, billingRepo.lastCmd.DailyFreeTokens.ActualTokens)
	require.Equal(t, paidCost, usageRepo.lastLog.TotalCost)
	require.Zero(t, usageRepo.lastLog.ActualCost)
	require.Zero(t, billingRepo.lastCmd.BalanceCost)
	require.Zero(t, billingRepo.lastCmd.APIKeyQuotaCost)

	svc.RecordCyberPolicyUsageLog(t.Context(), CyberPolicyUsageInput{
		APIKey: apiKey, Account: account, Model: "gpt-5", InputTokens: 100, OutputTokens: 40,
		DailyFreeTokens: DailyFreeTokensForTerminalUsage(ctx, 100, 40),
	})
	require.Equal(t, RequestTypeCyberBlocked, usageRepo.lastLog.RequestType)
	require.Equal(t, hold.hold.ID, billingRepo.lastCmd.RequestID)
	require.Zero(t, billingRepo.lastCmd.BalanceCost)
}
