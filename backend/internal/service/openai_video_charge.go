package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"unicode/utf8"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/shopspring/decimal"
)

const VideoChargeEndpoint = "/v1/sub2api/video/charges"

var errVideoChargeUnavailable = infraerrors.ServiceUnavailable("VIDEO_CHARGE_UNAVAILABLE", "Video billing is unavailable")

type VideoChargeInput struct {
	IdempotencyKey  string
	Model           string
	DurationSeconds int
	Resolution      string
}

type VideoChargeReceipt struct {
	RequestID       string  `json:"request_id"`
	UsageLogID      int64   `json:"usage_log_id"`
	Model           string  `json:"model"`
	DurationSeconds int     `json:"duration_seconds"`
	Resolution      string  `json:"resolution"`
	UnitPrice       float64 `json:"unit_price_usd_per_second"`
	RateMultiplier  float64 `json:"rate_multiplier"`
	ActualCost      float64 `json:"charged_usd"`
	BillingType     string  `json:"billing_type"`
}

type VideoChargeCommand struct {
	Billing   UsageBillingCommand
	Log       UsageLog
	UnitPrice float64
}

type videoChargeRepository interface {
	GetVideoCharge(ctx context.Context, requestID string, apiKeyID int64, fingerprint string) (*VideoChargeReceipt, error)
	ApplyVideoCharge(ctx context.Context, charge *VideoChargeCommand) (*VideoChargeReceipt, bool, error)
}

// ChargeVideo posts usage reported by the caller. An existing receipt takes
// precedence over current pricing and spend eligibility on a retry.
func (s *OpenAIGatewayService) ChargeVideo(ctx context.Context, key *APIKey, subscription *UserSubscription, input VideoChargeInput) (*VideoChargeReceipt, error) {
	if key == nil || key.User == nil || key.GroupID == nil || key.Group == nil || key.Group.Platform != PlatformOpenAI {
		return nil, infraerrors.Forbidden("VIDEO_CHARGE_PLATFORM_UNSUPPORTED", "Video charges require an OpenAI group API key")
	}
	input.IdempotencyKey = strings.TrimSpace(input.IdempotencyKey)
	if !validVideoChargeIdempotencyKey(input.IdempotencyKey) {
		return nil, infraerrors.BadRequest("INVALID_IDEMPOTENCY_KEY", "Idempotency-Key must contain 1 to 128 visible ASCII characters")
	}
	input.Model = strings.TrimSpace(input.Model)
	if input.Model == "" || !utf8.ValidString(input.Model) || strings.ContainsRune(input.Model, 0) || utf8.RuneCountInString(input.Model) > 100 {
		return nil, infraerrors.BadRequest("INVALID_VIDEO_MODEL", "model must contain 1 to 100 characters")
	}
	if input.DurationSeconds <= 0 || input.DurationSeconds > math.MaxInt32 {
		return nil, infraerrors.BadRequest("INVALID_VIDEO_DURATION", "duration_seconds must be a positive integer no greater than 2147483647")
	}
	resolution, ok := lookupVideoChargeResolution(input.Resolution)
	if !ok {
		return nil, infraerrors.BadRequest("INVALID_VIDEO_RESOLUTION", "resolution must be 100p, 480p, 720p, or 1080p")
	}

	repo, ok := s.usageBillingRepo.(videoChargeRepository)
	if !ok {
		return nil, errVideoChargeUnavailable
	}
	keyHash := sha256.Sum256([]byte(input.IdempotencyKey))
	requestID := "video-charge:" + hex.EncodeToString(keyHash[:25])
	payloadHash := sha256.Sum256([]byte(fmt.Sprintf("%q:%d:%s", input.Model, input.DurationSeconds, resolution)))
	fingerprint := hex.EncodeToString(payloadHash[:])
	if receipt, err := repo.GetVideoCharge(ctx, requestID, key.ID, fingerprint); err != nil || receipt != nil {
		return receipt, err
	}
	if key.Status == StatusAPIKeyExpired || key.IsExpired() {
		return nil, ErrAPIKeyExpired
	}
	if key.Group.UsesDailyFreeTokens(input.Model) {
		return nil, infraerrors.BadRequest("FREE_MODEL_ENDPOINT_UNSUPPORTED", DailyFreeTokenUnavailableMessage)
	}
	if !key.Group.ModelAllowlist.Allows(input.Model) {
		return nil, infraerrors.Forbidden("MODEL_NOT_ALLOWED", "The model is not allowed for this group")
	}

	billingType := BillingTypeBalance
	var subscriptionID *int64
	if key.Group.IsSubscriptionType() {
		if subscription == nil || subscription.UserID != key.UserID || subscription.GroupID != *key.GroupID {
			return nil, ErrSubscriptionNotFound
		}
		billingType = BillingTypeSubscription
		subscriptionID = &subscription.ID
	}

	pricing := s.resolveOpenAIChannelPricing(ctx, input.Model, key)
	price, ok := videoChargeUnitPrice(pricing, resolution)
	if !ok {
		return nil, infraerrors.BadRequest("VIDEO_PRICE_NOT_CONFIGURED", "No positive per-second video price is configured for this model and resolution")
	}
	multiplier := resolveVideoRateMultiplier(key, s.ResolveUserGroupRateMultiplier(ctx, key.UserID, *key.GroupID, key.Group.RateMultiplier))
	total, actual, err := calculateVideoChargeAmounts(price, input.DurationSeconds, multiplier)
	if err != nil {
		return nil, err
	}

	mode, endpoint := string(BillingModeVideo), VideoChargeEndpoint
	var channelID *int64
	if pricing.Source == PricingSourceChannel && pricing.channelPricing != nil && pricing.channelPricing.ChannelID > 0 {
		channelID = &pricing.channelPricing.ChannelID
	}
	noAccountCost := 0.0
	cmd := VideoChargeCommand{
		UnitPrice: price,
		Billing: UsageBillingCommand{
			RequestID: requestID, RequestFingerprint: fingerprint, APIKeyID: key.ID,
			UserID: key.UserID, Model: input.Model, BillingType: billingType,
			SubscriptionID: subscriptionID, MediaType: mode,
			APIKeyQuotaCost: actual, APIKeyRateLimitCost: actual,
		},
		Log: UsageLog{
			RequestID: requestID, UserID: key.UserID, APIKeyID: key.ID, GroupID: key.GroupID,
			SubscriptionID: subscriptionID, Model: input.Model, RequestedModel: input.Model, ChannelID: channelID,
			VideoCount: 1, VideoResolution: &resolution, VideoDurationSeconds: &input.DurationSeconds,
			BillingMode: &mode, BillingType: billingType, RequestType: RequestTypeSync, InboundEndpoint: &endpoint,
			TotalCost: total, ActualCost: actual, RateMultiplier: multiplier, AccountStatsCost: &noAccountCost,
		},
	}
	if billingType == BillingTypeSubscription {
		cmd.Billing.SubscriptionCost = actual
	} else {
		cmd.Billing.BalanceCost = actual
	}
	receipt, applied, err := repo.ApplyVideoCharge(ctx, &cmd)
	if err == nil && applied {
		s.invalidateVideoChargeCaches(ctx, key, billingType)
	}
	return receipt, err
}

func validVideoChargeIdempotencyKey(key string) bool {
	if len(key) == 0 || len(key) > 128 {
		return false
	}
	for i := range len(key) {
		if key[i] < '!' || key[i] > '~' {
			return false
		}
	}
	return true
}

func lookupVideoChargeResolution(resolution string) (string, bool) {
	if strings.EqualFold(strings.TrimSpace(resolution), "100p") {
		return "100p", true
	}
	return LookupVideoBillingResolution(resolution)
}

// Explicit resolution tiers are required for local charges. Generic default
// prices and video provider fallback prices do not identify a resolution tier.
func videoChargeUnitPrice(pricing *ResolvedPricing, resolution string) (float64, bool) {
	if pricing == nil || pricing.Mode != BillingModeVideo {
		return 0, false
	}
	for _, tier := range pricing.RequestTiers {
		if name, ok := lookupVideoChargeResolution(tier.TierLabel); ok && name == resolution && tier.PerRequestPrice != nil {
			price := *tier.PerRequestPrice
			return price, price > 0 && !math.IsInf(price, 0)
		}
	}
	return 0, false
}

func calculateVideoChargeAmounts(price float64, seconds int, multiplier float64) (total, actual float64, err error) {
	if multiplier <= 0 || multiplier >= 1e6 || math.IsNaN(multiplier) {
		return 0, 0, infraerrors.BadRequest("INVALID_VIDEO_MULTIPLIER", "A positive video billing multiplier is required")
	}
	base := decimal.NewFromFloat(price).Mul(decimal.NewFromInt(int64(seconds)))
	charged := base.Mul(decimal.NewFromFloat(multiplier)).Round(UsageBillingMonetaryScale)
	total, _ = base.Round(10).Float64()
	actual, _ = charged.Float64()
	if total >= 1e10 || actual >= 1e10 || actual <= 0 {
		return 0, 0, infraerrors.BadRequest("INVALID_VIDEO_CHARGE_AMOUNT", "Video charge is outside the supported monetary range")
	}
	return total, actual, nil
}

func (s *OpenAIGatewayService) invalidateVideoChargeCaches(ctx context.Context, key *APIKey, billingType int8) {
	cacheCtx, cancel := detachedBillingContext(ctx)
	defer cancel()
	if cache := s.billingCacheService; cache != nil {
		var err error
		if billingType == BillingTypeSubscription {
			err = cache.InvalidateSubscription(cacheCtx, key.UserID, *key.GroupID)
		} else {
			err = cache.InvalidateUserBalance(cacheCtx, key.UserID)
		}
		if err != nil {
			slog.Warn("invalidate video charge billing cache", "api_key_id", key.ID, "error", err)
		}
		if err := cache.InvalidateAPIKeyRateLimit(cacheCtx, key.ID); err != nil {
			slog.Warn("invalidate video charge rate limit cache", "api_key_id", key.ID, "error", err)
		}
	}
	if s.channelService != nil && s.channelService.authCacheInvalidator != nil {
		s.channelService.authCacheInvalidator.InvalidateAuthCacheByKey(cacheCtx, key.Key)
	}
}
