package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// ChargeVideo settles externally generated video usage for a native OpenAI group.
func (h *OpenAIGatewayHandler) ChargeVideo(c *gin.Context) {
	apiKey, ok := middleware.GetAPIKeyFromContext(c)
	if !ok || apiKey == nil {
		h.errorResponse(c, http.StatusUnauthorized, "authentication_error", "Invalid API key")
		return
	}
	if apiKey.GroupID == nil || apiKey.Group == nil || apiKey.Group.Platform != service.PlatformOpenAI {
		service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalFeatureGate)
		h.errorResponse(c, http.StatusNotFound, "not_found_error", "Video charges require a native OpenAI group")
		return
	}

	keys := c.Request.Header.Values("Idempotency-Key")
	if len(keys) != 1 || strings.TrimSpace(keys[0]) == "" {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "A single Idempotency-Key header is required")
		return
	}

	body, err := pkghttputil.ReadRequestBodyWithPrealloc(c.Request)
	if err != nil {
		if handleRequestBodyReadError(c, nil, err) {
			return
		}
		status, message := requestBodyReadFailure(nil, c.Request, err)
		h.errorResponse(c, status, "invalid_request_error", message)
		return
	}
	var request struct {
		Model           *string `json:"model"`
		DurationSeconds *int    `json:"duration_seconds"`
		Resolution      *string `json:"resolution"`
	}
	if err := json.Unmarshal(body, &request); err != nil || request.Model == nil || request.DurationSeconds == nil || request.Resolution == nil {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Request body must contain model, integer duration_seconds, and resolution")
		return
	}
	if h == nil || h.gatewayService == nil {
		h.errorResponse(c, http.StatusServiceUnavailable, "api_error", "Video charge service is unavailable")
		return
	}

	subscription, _ := middleware.GetSubscriptionFromContext(c)
	receipt, err := h.gatewayService.ChargeVideo(c.Request.Context(), apiKey, subscription, service.VideoChargeInput{
		IdempotencyKey:  keys[0],
		Model:           *request.Model,
		DurationSeconds: *request.DurationSeconds,
		Resolution:      *request.Resolution,
	})
	if err != nil {
		writeVideoChargeError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, receipt)
}

func writeVideoChargeError(c *gin.Context, err error) {
	appErr := infraerrors.FromError(err)
	status, code, message := int(appErr.Code), appErr.Reason, appErr.Message
	switch {
	case errors.Is(err, service.ErrUsageBillingRequestConflict) && status != http.StatusConflict:
		status = http.StatusConflict
		code = "IDEMPOTENCY_KEY_CONFLICT"
		message = "Idempotency-Key was already used for different video charge parameters"
	case errors.Is(err, service.ErrInsufficientBalance) && status == http.StatusBadRequest:
		// The shared sentinel originates in the redeem service. Gateway billing
		// treats insufficient balance as a forbidden operation.
		status = http.StatusForbidden
	}

	errType := "api_error"
	switch status {
	case http.StatusBadRequest, http.StatusConflict, http.StatusUnprocessableEntity:
		errType = "invalid_request_error"
	case http.StatusUnauthorized:
		errType = "authentication_error"
	case http.StatusForbidden:
		errType = "permission_error"
	case http.StatusNotFound:
		errType = "not_found_error"
	case http.StatusTooManyRequests:
		errType = "rate_limit_error"
	}
	body := gin.H{"type": errType, "message": message}
	if code != "" {
		body["code"] = code
	}
	c.JSON(status, gin.H{"error": body})
}
