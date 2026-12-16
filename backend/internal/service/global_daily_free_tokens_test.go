//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestGlobalDailyFreeTokenChargeMatchesRequestedModelAndDate(t *testing.T) {
	ctx := context.Background()
	settings := &SettingService{settingRepo: &stubSettingRepo{}}
	settings.storeGlobalDailyFreeTokenPolicy(GlobalDailyFreeTokenPolicy{
		Enabled: true, Model: "deepseek-v4.1-flash", DailyTokens: 100_000_000,
	}, time.Minute)
	usage := &UsageLog{RequestedModel: "deepseek-v4.1-flash", Model: "auto/deepseek-v4.1-flash", ActualCost: 0.0125}
	beforeMidnight := time.Date(2026, 12, 16, 15, 59, 59, 0, time.UTC)
	charge := settings.globalFreeTokenCharge(ctx, nil, usage, 50_000, beforeMidnight)
	require.NotNil(t, charge)
	require.Equal(t, "2026-12-16", charge.Day)
	require.EqualValues(t, 100_000_000, charge.Limit)
	require.EqualValues(t, 50_000, charge.Tokens)
	require.Equal(t, usage.ActualCost, charge.ActualCost)
	require.Equal(t, "2026-12-17", settings.globalFreeTokenCharge(ctx, nil, usage, 10, beforeMidnight.Add(time.Second)).Day)
	require.Nil(t, settings.globalFreeTokenCharge(ctx, nil, usage, 0, beforeMidnight))
	require.Nil(t, settings.globalFreeTokenCharge(ctx, &config.Config{RunMode: config.RunModeSimple}, usage, 10, beforeMidnight))

	usage.RequestedModel = "deepseek-v4.1-flash-free"
	usage.Model = "deepseek-v4.1-flash"
	require.Nil(t, settings.globalFreeTokenCharge(ctx, nil, usage, 10, beforeMidnight))
}
