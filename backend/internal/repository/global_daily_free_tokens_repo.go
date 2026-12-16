package repository

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func (r *usageBillingRepository) GetGlobalDailyFreeTokenUsage(ctx context.Context, userID int64, model, day string) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errors.New("usage billing repository db is nil")
	}
	var used int64
	err := r.db.QueryRowContext(ctx, `
		SELECT used_tokens FROM global_daily_free_token_usage
		WHERE user_id = $1 AND model = $2 AND quota_day = $3::date
	`, userID, model, day).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return used, err
}

func settleGlobalDailyFreeTokens(ctx context.Context, tx *sql.Tx, cmd *service.UsageBillingCommand) (*service.GlobalFreeTokenResult, error) {
	charge := cmd.GlobalFreeTokens
	if log := charge.UsageLog; log == nil || log.UserID != cmd.UserID || log.APIKeyID != cmd.APIKeyID {
		return nil, errors.New("invalid global free token usage log")
	}
	if strings.TrimSpace(charge.Model) == "" || charge.Limit < 0 || charge.Tokens < 0 ||
		charge.ActualCost < 0 || math.IsNaN(charge.ActualCost) || math.IsInf(charge.ActualCost, 0) {
		return nil, errors.New("invalid global free token charge")
	}

	freeTokens, err := consumeGlobalDailyFreeTokens(ctx, tx, cmd.UserID, charge)
	if err != nil {
		return nil, err
	}
	actualCost := charge.ActualCost
	if freeTokens > 0 {
		paidTokens := charge.Tokens - freeTokens
		// Keep the token ratio in decimal until the final billing quantization.
		actualCost = decimal.NewFromFloat(actualCost).Mul(decimal.NewFromInt(paidTokens)).
			DivRound(decimal.NewFromInt(charge.Tokens), 24).InexactFloat64()
	}
	actualCost = service.QuantizeUsageBillingAmount(actualCost)

	// Each enabled user billing effect uses the same raw ActualCost in the command builder.
	for _, cost := range []*float64{&cmd.BalanceCost, &cmd.SubscriptionCost, &cmd.APIKeyQuotaCost, &cmd.APIKeyRateLimitCost} {
		if *cost > 0 {
			*cost = actualCost
		}
	}
	return &service.GlobalFreeTokenResult{ActualCost: actualCost, FreeTokens: freeTokens}, nil
}

func consumeGlobalDailyFreeTokens(ctx context.Context, tx *sql.Tx, userID int64, charge *service.GlobalFreeTokenCharge) (int64, error) {
	if charge.Limit == 0 || charge.Tokens == 0 {
		return 0, nil
	}
	// Concurrent first uses share a single counter row. Read it under lock in a
	// separate statement so the current usage is visible after waiting on an insert.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO global_daily_free_token_usage (user_id, model, quota_day)
		VALUES ($1, $2, $3::date)
		ON CONFLICT (user_id, model, quota_day) DO NOTHING
	`, userID, charge.Model, charge.Day); err != nil {
		return 0, err
	}
	var used int64
	if err := tx.QueryRowContext(ctx, `
		SELECT used_tokens FROM global_daily_free_token_usage
		WHERE user_id = $1 AND model = $2 AND quota_day = $3::date
		FOR UPDATE
	`, userID, charge.Model, charge.Day).Scan(&used); err != nil {
		return 0, err
	}
	freeTokens := min(charge.Tokens, max(0, charge.Limit-used))
	if freeTokens == 0 {
		return 0, nil
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE global_daily_free_token_usage SET used_tokens = $4
		WHERE user_id = $1 AND model = $2 AND quota_day = $3::date
	`, userID, charge.Model, charge.Day, used+freeTokens)
	return freeTokens, err
}
