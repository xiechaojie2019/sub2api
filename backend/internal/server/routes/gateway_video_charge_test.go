package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const videoChargeBody = `{"model":"video-example","duration_seconds":5,"resolution":"720p"}`

type videoChargeAPIKeyRepo struct{ keyBillingRouteAPIKeyRepo }

func (*videoChargeAPIKeyRepo) UpdateLastUsed(context.Context, int64, time.Time) error {
	return nil
}

type videoChargeReplayRepo struct {
	service.UsageBillingRepository
	receipt *service.VideoChargeReceipt
	lookups int
}

func (r *videoChargeReplayRepo) GetVideoCharge(_ context.Context, _ string, _ int64, _ string) (*service.VideoChargeReceipt, error) {
	r.lookups++
	return r.receipt, nil
}

func (*videoChargeReplayRepo) ApplyVideoCharge(context.Context, *service.VideoChargeCommand) (*service.VideoChargeReceipt, bool, error) {
	panic("these route fixtures never apply a new charge")
}

type videoChargeSubscriptionRepo struct {
	service.UserSubscriptionRepository
	subscription *service.UserSubscription
	lookups      int
}

func (r *videoChargeSubscriptionRepo) GetActiveByUserIDAndGroupID(_ context.Context, userID, groupID int64) (*service.UserSubscription, error) {
	r.lookups++
	if r.subscription != nil && r.subscription.UserID == userID && r.subscription.GroupID == groupID {
		return r.subscription, nil
	}
	return nil, service.ErrSubscriptionNotFound
}

func newVideoChargeRouteKey() *service.APIKey {
	group := &service.Group{ID: 42, Platform: service.PlatformOpenAI, Status: service.StatusActive}
	user := &service.User{ID: 7, Status: service.StatusActive}
	return &service.APIKey{
		ID: 123, Key: "video-charge-test-key", Status: service.StatusActive,
		GroupID: &group.ID, Group: group, UserID: user.ID, User: user,
	}
}

func newVideoChargeRouteRouter(t *testing.T, key *service.APIKey, mode string, billingRepo *videoChargeReplayRepo, subscriptionRepo *videoChargeSubscriptionRepo) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{
		RunMode: mode,
		Gateway: config.GatewayConfig{MaxBodySize: 1024, TextMaxBodySize: 1024},
	}
	apiKeyRepo := &videoChargeAPIKeyRepo{keyBillingRouteAPIKeyRepo{apiKey: key}}
	apiKeyService := service.NewAPIKeyService(apiKeyRepo, nil, nil, nil, nil, nil, cfg)
	var subscriptionService *service.SubscriptionService
	if subscriptionRepo != nil {
		subscriptionService = service.NewSubscriptionService(nil, subscriptionRepo, nil, nil, cfg)
		t.Cleanup(subscriptionService.Stop)
	}
	gatewayService := service.NewOpenAIGatewayService(
		nil, nil, billingRepo, nil, nil, nil, nil, cfg, nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	gatewayHandler := handler.NewOpenAIGatewayHandler(gatewayService, nil, nil, nil, nil, nil, nil, nil, cfg)
	router := gin.New()
	auth := middleware.NewAPIKeyAuthMiddleware(apiKeyService, subscriptionService, cfg)
	RegisterGatewayRoutes(router, &handler.Handlers{
		Gateway: &handler.GatewayHandler{}, OpenAIGateway: gatewayHandler,
	}, auth, apiKeyService, subscriptionService, nil, nil, nil, cfg)

	// Keep auth active on adjacent method/path probes so they exercise the
	// billing exception, rather than only checking for unregistered routes.
	unexpected := func(c *gin.Context) { c.Status(http.StatusNoContent) }
	router.GET(service.VideoChargeEndpoint, gin.HandlerFunc(auth), unexpected)
	router.POST(service.VideoChargeEndpoint+"/other", gin.HandlerFunc(auth), unexpected)
	return router
}

func serveVideoChargeRoute(router *gin.Engine, method, path, credential, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if credential != "" {
		r.Header.Set("Authorization", "Bearer "+credential)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Idempotency-Key", "video-job-1")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

func TestGatewayVideoChargeReplaysAfterBalanceExhaustion(t *testing.T) {
	key := newVideoChargeRouteKey()
	key.Group.ModelAllowlist = service.GroupModelAllowlist{Enabled: true, Models: []string{"some-other-model"}}
	billing := &videoChargeReplayRepo{receipt: &service.VideoChargeReceipt{
		RequestID: "video-charge:example", UsageLogID: 50, Model: "video-example", DurationSeconds: 5,
		Resolution: "720p", UnitPrice: 0.2, RateMultiplier: 0.8, ActualCost: 0.8, BillingType: "balance",
	}}
	router := newVideoChargeRouteRouter(t, key, config.RunModeStandard, billing, nil)

	w := serveVideoChargeRoute(router, http.MethodPost, service.VideoChargeEndpoint, key.Key, videoChargeBody)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	require.JSONEq(t, `{
		"request_id":"video-charge:example","usage_log_id":50,"model":"video-example",
		"duration_seconds":5,"resolution":"720p","unit_price_usd_per_second":0.2,
		"rate_multiplier":0.8,"charged_usd":0.8,"billing_type":"balance"
	}`, w.Body.String())

	w = serveVideoChargeRoute(router, http.MethodPost, service.VideoChargeEndpoint, key.Key,
		`{"model":"video-example","duration_seconds":5,"duration_seconds":6,"resolution":"720p"}`)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "more than once")

	for _, probe := range []struct{ method, path string }{
		{http.MethodGet, service.VideoChargeEndpoint},
		{http.MethodPost, service.VideoChargeEndpoint + "/other"},
		{http.MethodPost, "/v1/responses"},
	} {
		w = serveVideoChargeRoute(router, probe.method, probe.path, key.Key, videoChargeBody)
		require.Equal(t, http.StatusForbidden, w.Code, probe.path)
		require.Contains(t, w.Body.String(), "INSUFFICIENT_BALANCE")
	}
	require.Equal(t, 1, billing.lookups)
}

func TestGatewayVideoChargePreservesAuthentication(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*service.APIKey)
		status int
		code   string
	}{
		{"missing credentials", nil, http.StatusUnauthorized, "API_KEY_REQUIRED"},
		{"invalid credentials", func(key *service.APIKey) { key.Key = "other-key" }, http.StatusUnauthorized, "INVALID_API_KEY"},
		{"disabled key", func(key *service.APIKey) { key.Status = service.StatusDisabled }, http.StatusUnauthorized, "API_KEY_DISABLED"},
		{"inactive user", func(key *service.APIKey) { key.User.Status = service.StatusDisabled }, http.StatusUnauthorized, "USER_INACTIVE"},
		{"disabled group", func(key *service.APIKey) { key.Group.Status = service.StatusDisabled }, http.StatusForbidden, "GROUP_DISABLED"},
		{"restricted IP", func(key *service.APIKey) { key.IPWhitelist = []string{"192.0.2.99"} }, http.StatusForbidden, "ACCESS_DENIED"},
		{"ungrouped key", func(key *service.APIKey) { key.GroupID, key.Group = nil, nil }, http.StatusNotFound, "native OpenAI group"},
		{"composite group", func(key *service.APIKey) { key.Group.Platform = service.PlatformComposite }, http.StatusNotFound, "native OpenAI group"},
		{"Grok group", func(key *service.APIKey) { key.Group.Platform = service.PlatformGrok }, http.StatusNotFound, "native OpenAI group"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			key := newVideoChargeRouteKey()
			credential := key.Key
			if tt.change == nil {
				credential = ""
			} else {
				tt.change(key)
			}
			billing := &videoChargeReplayRepo{}
			router := newVideoChargeRouteRouter(t, key, config.RunModeStandard, billing, nil)
			w := serveVideoChargeRoute(router, http.MethodPost, service.VideoChargeEndpoint, credential, videoChargeBody)
			require.Equal(t, tt.status, w.Code)
			require.Contains(t, w.Body.String(), tt.code)
			require.Zero(t, billing.lookups)
		})
	}
}

func TestGatewayVideoChargeLoadsSubscription(t *testing.T) {
	for _, mode := range []string{config.RunModeStandard, config.RunModeSimple} {
		t.Run(mode, func(t *testing.T) {
			key := newVideoChargeRouteKey()
			key.Group.SubscriptionType = service.SubscriptionTypeSubscription
			subscriptions := &videoChargeSubscriptionRepo{subscription: &service.UserSubscription{
				ID: 50, UserID: key.UserID, GroupID: *key.GroupID,
			}}
			billing := &videoChargeReplayRepo{}
			router := newVideoChargeRouteRouter(t, key, mode, billing, subscriptions)
			w := serveVideoChargeRoute(router, http.MethodPost, service.VideoChargeEndpoint, key.Key, videoChargeBody)
			// The fixture has no model pricing. Reaching the pricing check proves
			// the service received the subscription from the middleware.
			require.Equal(t, http.StatusBadRequest, w.Code)
			require.Contains(t, w.Body.String(), "VIDEO_PRICE_NOT_CONFIGURED")
			require.Equal(t, 1, subscriptions.lookups)
			require.Equal(t, 1, billing.lookups)
		})
	}
}
