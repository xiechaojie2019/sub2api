package repository

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func (r *usageBillingRepository) ReserveDailyFreeTokens(ctx context.Context, hold service.DailyFreeTokenReservation) (int64, bool, error) {
	var tokens int64
	err := r.db.QueryRowContext(ctx, `
        WITH admitted AS (
            INSERT INTO daily_free_token_usage (user_id, group_id, quota_day, reserved_tokens)
            SELECT $1, $2, $3::date, $4::bigint WHERE $4 > 0 AND $4 <= $5
            ON CONFLICT (user_id, group_id, quota_day) DO UPDATE
            SET reserved_tokens = daily_free_token_usage.reserved_tokens + EXCLUDED.reserved_tokens
            WHERE daily_free_token_usage.used_tokens + daily_free_token_usage.reserved_tokens <= $5 - EXCLUDED.reserved_tokens
            RETURNING user_id, group_id, quota_day
        )
        INSERT INTO daily_free_token_reservations (request_id, user_id, group_id, quota_day, tokens)
        SELECT $6, user_id, group_id, quota_day, $4 FROM admitted
        RETURNING tokens`, hold.UserID, hold.GroupID, hold.Day, hold.Tokens, hold.Limit, hold.ID).Scan(&tokens)
	if err == nil {
		return 0, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	used, reserved, err := r.GetDailyFreeTokenUsage(ctx, hold.UserID, hold.GroupID, hold.Day)
	return max(0, hold.Limit-used-reserved), false, err
}

func (r *usageBillingRepository) GetDailyFreeTokenUsage(ctx context.Context, userID, groupID int64, day string) (used, reserved int64, err error) {
	err = r.db.QueryRowContext(ctx, `
		SELECT used_tokens, reserved_tokens
		FROM daily_free_token_usage WHERE user_id = $1 AND group_id = $2 AND quota_day = $3::date`,
		userID, groupID, day).Scan(&used, &reserved)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return used, reserved, err
}

func (r *usageBillingRepository) ReleaseDailyFreeTokens(ctx context.Context, id string, userID int64) error {
	return finalizeDailyFreeTokens(ctx, r.db, id, userID, 0)
}

type freeTokenSQLExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func finalizeDailyFreeTokens(ctx context.Context, db freeTokenSQLExecutor, id string, userID, actualTokens int64) error {
	result, err := db.ExecContext(ctx, `
        WITH hold AS (
            DELETE FROM daily_free_token_reservations WHERE request_id = $1 AND user_id = $2
            RETURNING user_id, group_id, quota_day, tokens
        )
        UPDATE daily_free_token_usage AS daily
        SET reserved_tokens = daily.reserved_tokens - hold.tokens,
            used_tokens = daily.used_tokens + $3
        FROM hold
        WHERE daily.user_id = hold.user_id AND daily.group_id = hold.group_id AND daily.quota_day = hold.quota_day`,
		id, userID, actualTokens)
	if err != nil || actualTokens == 0 {
		return err
	}
	rows, err := result.RowsAffected()
	if err == nil && rows != 1 {
		return errors.New("daily free token reservation missing at settlement")
	}
	return err
}
