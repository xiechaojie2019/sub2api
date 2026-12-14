package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

type videoChargeRepoStub struct {
	UsageBillingBatchRepository
	command     *VideoChargeCommand
	receipt     *VideoChargeReceipt
	fingerprint string
}

func (r *videoChargeRepoStub) GetVideoCharge(_ context.Context, _ string, _ int64, fingerprint string) (*VideoChargeReceipt, error) {
	if r.receipt != nil && fingerprint != r.fingerprint {
		return nil, ErrUsageBillingRequestConflict
	}
	return r.receipt, nil
}

func (r *videoChargeRepoStub) ApplyVideoCharge(_ context.Context, command *VideoChargeCommand) (*VideoChargeReceipt, bool, error) {
	r.command = command
	return &VideoChargeReceipt{RequestID: command.Billing.RequestID, ActualCost: command.Log.ActualCost}, true, nil
}

func TestChargeVideoUsesConfiguredResolutionAndDuration(t *testing.T) {
	repo := &videoChargeRepoStub{}
	lanes := NewUsageBillingLaneCombiner(repo)
	svc := &OpenAIGatewayService{usageBillingRepo: ProvideUsageBillingRepository(lanes), resolver: &ModelPricingResolver{}}
	id := int64(10)
	price100, price720, price1080 := .01, .03, .09
	group := &Group{
		ID: id, Platform: PlatformOpenAI, RateMultiplier: 1.5,
		ModelPricing: []ChannelModelPricing{{
			Models: []string{"external-video"}, BillingMode: BillingModeVideo,
			Intervals: []PricingInterval{
				{TierLabel: "100p", PerRequestPrice: &price100},
				{TierLabel: "720p", PerRequestPrice: &price720},
				{TierLabel: "1080p", PerRequestPrice: &price1080},
			},
		}},
	}
	key := &APIKey{ID: 123, UserID: 456, User: &User{ID: 456}, GroupID: &id, Group: group}
	input := VideoChargeInput{IdempotencyKey: "job-123", Model: "external-video", DurationSeconds: 20, Resolution: "720p"}

	receipt, err := svc.ChargeVideo(context.Background(), key, nil, input)
	require.NoError(t, err)
	require.Equal(t, .9, receipt.ActualCost)
	require.Equal(t, key.ID, repo.command.Log.APIKeyID)
	require.Equal(t, .6, repo.command.Log.TotalCost)
	require.Equal(t, 20, *repo.command.Log.VideoDurationSeconds)
	require.Equal(t, .9, repo.command.Billing.BalanceCost)
	require.Equal(t, .9, repo.command.Billing.APIKeyQuotaCost)
	require.Zero(t, repo.command.Log.AccountID)

	input.IdempotencyKey = "job-124"
	input.Resolution = "1080p"
	receipt, err = svc.ChargeVideo(context.Background(), key, nil, input)
	require.NoError(t, err)
	require.Equal(t, 2.7, receipt.ActualCost)

	input.IdempotencyKey = "job-125"
	input.Resolution = "100p"
	receipt, err = svc.ChargeVideo(context.Background(), key, nil, input)
	require.NoError(t, err)
	require.Equal(t, .3, receipt.ActualCost)
	require.Equal(t, price100, repo.command.UnitPrice)
	require.Equal(t, "100p", *repo.command.Log.VideoResolution)

	input.IdempotencyKey = "job-126"
	input.Resolution = "480p"
	_, err = svc.ChargeVideo(context.Background(), key, nil, input)
	require.ErrorContains(t, err, "VIDEO_PRICE_NOT_CONFIGURED")
	input.Resolution = "4k"
	_, err = svc.ChargeVideo(context.Background(), key, nil, input)
	require.ErrorContains(t, err, "INVALID_VIDEO_RESOLUTION")
	group.Platform = PlatformGrok
	_, err = svc.ChargeVideo(context.Background(), key, nil, input)
	require.ErrorContains(t, err, "VIDEO_CHARGE_PLATFORM_UNSUPPORTED")
}

func TestChargeVideoReplayPreservesOriginalReceipt(t *testing.T) {
	repo := &videoChargeRepoStub{}
	svc := &OpenAIGatewayService{usageBillingRepo: repo, resolver: &ModelPricingResolver{}}
	id := int64(10)
	price := .03
	group := &Group{
		ID: id, Platform: PlatformOpenAI, RateMultiplier: 1,
		ModelPricing: []ChannelModelPricing{{Models: []string{"external-video"}, BillingMode: BillingModeVideo,
			Intervals: []PricingInterval{{TierLabel: "720p", PerRequestPrice: &price}}}},
	}
	key := &APIKey{ID: 123, UserID: 456, User: &User{ID: 456}, GroupID: &id, Group: group}
	input := VideoChargeInput{IdempotencyKey: "job-123", Model: "external-video", DurationSeconds: 20, Resolution: "720p"}

	first, err := svc.ChargeVideo(context.Background(), key, nil, input)
	require.NoError(t, err)
	repo.receipt, repo.fingerprint = first, repo.command.Billing.RequestFingerprint
	repo.command = nil
	group.ModelPricing = nil
	key.Status = StatusAPIKeyQuotaExhausted

	retry, err := svc.ChargeVideo(context.Background(), key, nil, input)
	require.NoError(t, err)
	require.Equal(t, first, retry)
	require.Nil(t, repo.command)
	input.DurationSeconds++
	_, err = svc.ChargeVideo(context.Background(), key, nil, input)
	require.ErrorIs(t, err, ErrUsageBillingRequestConflict)
}

func TestVideoChargeUnitPriceRequiresNamedSecondPricing(t *testing.T) {
	price := .05
	for _, mode := range []BillingMode{BillingModeToken, BillingModeImage, BillingModePerRequest, BillingModeVideo} {
		pricing := &ResolvedPricing{Mode: mode, DefaultPerRequestPrice: price}
		_, ok := videoChargeUnitPrice(pricing, "480p")
		require.False(t, ok)
		pricing.RequestTiers = []PricingInterval{{TierLabel: "480p", PerRequestPrice: &price}}
		got, ok := videoChargeUnitPrice(pricing, "480p")
		require.Equal(t, mode == BillingModeVideo, ok)
		if ok {
			require.Equal(t, price, got)
		}
	}
}
