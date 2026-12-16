package service

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/google/uuid"
)

const DailyFreeTokenUnavailableMessage = "This model's free token allowance is available on HTTP Chat Completions and Responses only."

// One explicitly configured model (and any listed aliases) shares the group's
// allowance. Adding or renaming an alias leaves the current day's counter intact.
func (g *Group) DailyFreeTokenPricing() *ChannelModelPricing {
	if g == nil {
		return nil
	}
	for i := range g.ModelPricing {
		if g.ModelPricing[i].DailyFreeTokens > 0 {
			return &g.ModelPricing[i]
		}
	}
	return nil
}

func (g *Group) UsesDailyFreeTokens(model string) bool {
	rule := g.DailyFreeTokenPricing()
	return rule != nil && slices.ContainsFunc(rule.Models, func(alias string) bool {
		return strings.EqualFold(strings.TrimSpace(alias), strings.TrimSpace(model))
	})
}

func validateDailyFreeTokenPricing(platform, subscriptionType string, exclusive bool, pricing []ChannelModelPricing) error {
	enabled := false
	invalid := func(message string) error {
		return infraerrors.BadRequest("INVALID_DAILY_FREE_TOKEN_CONFIG", message)
	}
	for _, entry := range pricing {
		if entry.DailyFreeTokens == 0 && entry.FreeTokenRequestLimit == 0 {
			continue
		}
		if enabled || !exclusive || platform != PlatformOpenAI || subscriptionType != SubscriptionTypeStandard {
			return invalid("Only one daily free token rule is allowed in an exclusive OpenAI balance group")
		}
		if entry.Platform != PlatformOpenAI || (entry.BillingMode != "" && entry.BillingMode != BillingModeToken) {
			return invalid("Daily free tokens require an OpenAI token pricing entry")
		}
		if entry.DailyFreeTokens <= 0 || entry.DailyFreeTokens > 1_000_000_000_000 ||
			entry.FreeTokenRequestLimit <= 0 || entry.FreeTokenRequestLimit > entry.DailyFreeTokens {
			return invalid("Enter a positive daily token allowance and a per-request upper bound within that allowance")
		}
		for _, model := range entry.Models {
			if model == "" || strings.ContainsAny(model, "*?") {
				return invalid("Daily free tokens require exact model names or aliases")
			}
		}
		enabled = true
	}
	return nil
}

type DailyFreeTokenReservation struct {
	ID      string
	UserID  int64
	GroupID int64
	Day     string
	Tokens  int64
	Limit   int64
}

type DailyFreeTokenSettlement struct {
	ReservationID string
	ActualTokens  int64 // zero keeps the reservation when final usage is unknown
}

type dailyFreeTokenRepository interface {
	ReserveDailyFreeTokens(ctx context.Context, hold DailyFreeTokenReservation) (remaining int64, accepted bool, err error)
	ReleaseDailyFreeTokens(ctx context.Context, id string, userID int64) error
}

type DailyFreeTokenStatus struct {
	Models          []string  `json:"models"`
	LimitTokens     int64     `json:"limit_tokens"`
	UsedTokens      int64     `json:"used_tokens"`
	ReservedTokens  int64     `json:"reserved_tokens"`
	RemainingTokens int64     `json:"remaining_tokens"`
	ResetsAt        time.Time `json:"resets_at"`
}

type dailyFreeTokenStatusReader interface {
	GetDailyFreeTokenUsage(ctx context.Context, userID, groupID int64, day string) (used, reserved int64, err error)
}

func (s *OpenAIGatewayService) DailyFreeTokenStatus(ctx context.Context, key *APIKey, now time.Time) (*DailyFreeTokenStatus, error) {
	if key == nil || key.Group.DailyFreeTokenPricing() == nil {
		return nil, nil
	}
	repo, ok := s.usageBillingRepo.(dailyFreeTokenStatusReader)
	if !ok {
		return nil, ErrBillingServiceUnavailable
	}
	rule := key.Group.DailyFreeTokenPricing()
	day, reset := dailyFreeTokenWindow(now)
	used, reserved, err := repo.GetDailyFreeTokenUsage(ctx, key.UserID, key.Group.ID, day)
	if err != nil {
		return nil, err
	}
	remaining := rule.DailyFreeTokens - used - reserved
	if remaining < 0 {
		remaining = 0
	}
	return &DailyFreeTokenStatus{
		Models: rule.Models, LimitTokens: rule.DailyFreeTokens, UsedTokens: used, ReservedTokens: reserved,
		RemainingTokens: remaining, ResetsAt: reset,
	}, nil
}

type DailyFreeTokenQuotaError struct {
	Remaining int64
	ResetsAt  time.Time
}

func (e *DailyFreeTokenQuotaError) Error() string {
	return fmt.Sprintf("Insufficient daily free tokens. Available: %d. Resets at %s.", e.Remaining, e.ResetsAt.Format(time.RFC3339))
}

// Beijing time has a fixed UTC+08:00 offset for this rolling deployment.
func dailyFreeTokenWindow(now time.Time) (string, time.Time) {
	local := now.In(time.FixedZone("Asia/Shanghai", 8*60*60))
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, local.Location())
	return midnight.Format(time.DateOnly), midnight.AddDate(0, 0, 1)
}

type dailyFreeTokenAttempt struct {
	hold      DailyFreeTokenReservation
	uncertain bool
}

type dailyFreeTokenAttemptKey struct{}

// BeginDailyFreeTokenAttempt is called after the normal balance and group
// checks, for each upstream scheduling attempt. The reservation covers the
// configured upper bound for total tokens of one upstream generation.
func (s *OpenAIGatewayService) BeginDailyFreeTokenAttempt(ctx context.Context, key *APIKey, model string) (context.Context, error) {
	if key == nil || !key.Group.UsesDailyFreeTokens(model) {
		return ctx, nil
	}
	rule := key.Group.DailyFreeTokenPricing()
	if key.User == nil || key.UserID <= 0 || !key.Group.IsExclusive || key.Group.Platform != PlatformOpenAI ||
		key.Group.IsSubscriptionType() || rule.FreeTokenRequestLimit <= 0 ||
		(s.cfg != nil && s.cfg.RunMode == config.RunModeSimple) {
		return ctx, ErrBillingServiceUnavailable
	}
	repo, ok := s.usageBillingRepo.(dailyFreeTokenRepository)
	if !ok {
		return ctx, ErrBillingServiceUnavailable
	}
	day, reset := dailyFreeTokenWindow(time.Now())
	hold := DailyFreeTokenReservation{
		ID: "daily-free:" + uuid.NewString(), UserID: key.UserID, GroupID: key.Group.ID,
		Day: day, Tokens: rule.FreeTokenRequestLimit, Limit: rule.DailyFreeTokens,
	}
	remaining, accepted, err := repo.ReserveDailyFreeTokens(ctx, hold)
	if err != nil {
		return ctx, ErrBillingServiceUnavailable.WithCause(err)
	}
	if !accepted {
		return ctx, &DailyFreeTokenQuotaError{Remaining: remaining, ResetsAt: reset}
	}
	return context.WithValue(ctx, dailyFreeTokenAttemptKey{}, &dailyFreeTokenAttempt{hold: hold}), nil
}

func dailyFreeAttemptFromContext(ctx context.Context) *dailyFreeTokenAttempt {
	attempt, _ := ctx.Value(dailyFreeTokenAttemptKey{}).(*dailyFreeTokenAttempt)
	return attempt
}

// FinishDailyFreeTokenAttempt keeps holds over uncertain execution and attaches
// the final usage to the normal deduplicated billing transaction when available.
func (s *OpenAIGatewayService) FinishDailyFreeTokenAttempt(ctx context.Context, result *OpenAIForwardResult, forwardErr error) {
	attempt := dailyFreeAttemptFromContext(ctx)
	if attempt == nil {
		return
	}
	if result != nil {
		var actualTokens int64
		if forwardErr == nil && !result.ClientDisconnect {
			actualTokens = int64(max(result.Usage.InputTokens, 0)) + int64(max(result.Usage.OutputTokens, 0))
		}
		result.DailyFreeTokens = dailyFreeTokenSettlement(attempt, actualTokens)
		if attempt.uncertain || actualTokens > 0 {
			return
		}
	}
	if attempt.uncertain {
		return
	}
	billingCtx, cancel := detachedBillingContext(ctx)
	defer cancel()
	repo := s.usageBillingRepo.(dailyFreeTokenRepository)
	if err := repo.ReleaseDailyFreeTokens(billingCtx, attempt.hold.ID, attempt.hold.UserID); err != nil {
		logger.LegacyPrintf("service.openai_gateway", "daily free token reservation release failed: %v", err)
	}
}

// DailyFreeTokensForTerminalUsage covers terminal upstream errors that have
// their own usage-recording path. Missing token counts keep the reservation.
func DailyFreeTokensForTerminalUsage(ctx context.Context, inputTokens, outputTokens int) *DailyFreeTokenSettlement {
	attempt := dailyFreeAttemptFromContext(ctx)
	if attempt == nil {
		return nil
	}
	return dailyFreeTokenSettlement(attempt, int64(max(inputTokens, 0))+int64(max(outputTokens, 0)))
}

func dailyFreeTokenSettlement(attempt *dailyFreeTokenAttempt, actualTokens int64) *DailyFreeTokenSettlement {
	if actualTokens > attempt.hold.Tokens {
		logger.LegacyPrintf("service.openai_gateway", "daily free token upper bound exceeded: group=%d reserved=%d actual=%d",
			attempt.hold.GroupID, attempt.hold.Tokens, actualTokens)
	}
	return &DailyFreeTokenSettlement{ReservationID: attempt.hold.ID, ActualTokens: actualTokens}
}

func freeTokenUpstreamRejected(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
		http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity, http.StatusTooManyRequests:
		return true
	}
	return false
}
