package service

import (
	"context"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
)

type globalDailyFreeTokenStatusReader interface {
	GetGlobalDailyFreeTokenUsage(ctx context.Context, userID int64, model, day string) (int64, error)
}

func (s *SettingService) UsesGlobalDailyFreeTokens(ctx context.Context, model string) bool {
	if s == nil || model == "" {
		return false
	}
	policy := s.GetGlobalDailyFreeTokenPolicy(ctx)
	return policy.Enabled && policy.Model == model
}

func (s *OpenAIGatewayService) UsesGlobalDailyFreeTokens(ctx context.Context, model string) bool {
	return s != nil && (s.cfg == nil || s.cfg.RunMode != config.RunModeSimple) && s.settingService.UsesGlobalDailyFreeTokens(ctx, model)
}

func (s *SettingService) globalFreeTokenCharge(ctx context.Context, cfg *config.Config, usage *UsageLog, tokens int64, pricingAt time.Time) *GlobalFreeTokenCharge {
	if s == nil || (cfg != nil && cfg.RunMode == config.RunModeSimple) || usage == nil || tokens <= 0 ||
		(usage.BillingMode != nil && *usage.BillingMode != "" && *usage.BillingMode != string(BillingModeToken)) {
		return nil
	}
	policy := s.GetGlobalDailyFreeTokenPolicy(ctx)
	if !policy.Enabled || policy.DailyTokens <= 0 || policy.Model != usage.RequestedModel {
		return nil
	}
	day, _ := dailyFreeTokenWindow(pricingAt)
	return &GlobalFreeTokenCharge{
		Model:      policy.Model,
		Day:        day,
		Limit:      policy.DailyTokens,
		Tokens:     tokens,
		ActualCost: usage.ActualCost,
		UsageLog:   usage,
	}
}

func (s *OpenAIGatewayService) GlobalDailyFreeTokenStatus(ctx context.Context, userID int64, now time.Time) (*DailyFreeTokenStatus, error) {
	if s == nil || s.settingService == nil {
		return nil, nil
	}
	policy := s.settingService.GetGlobalDailyFreeTokenPolicy(ctx)
	if !policy.Enabled {
		return nil, nil
	}
	repo, ok := s.usageBillingRepo.(globalDailyFreeTokenStatusReader)
	if !ok {
		return nil, ErrBillingServiceUnavailable
	}
	day, reset := dailyFreeTokenWindow(now)
	used, err := repo.GetGlobalDailyFreeTokenUsage(ctx, userID, policy.Model, day)
	if err != nil {
		return nil, err
	}
	remaining := policy.DailyTokens - used
	if remaining < 0 {
		remaining = 0
	}
	return &DailyFreeTokenStatus{
		Models:          []string{policy.Model},
		LimitTokens:     policy.DailyTokens,
		UsedTokens:      used,
		RemainingTokens: remaining,
		ResetsAt:        reset,
	}, nil
}
