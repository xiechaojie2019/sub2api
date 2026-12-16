package handler

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// A reservation covers a single text generation. Client-side function calls
// are part of that generation, but hosted tools can perform additional work.
func (h *OpenAIGatewayHandler) checkDailyFreeTokenRequest(c *gin.Context, body []byte) bool {
	request := gjson.ParseBytes(body)
	if request.Get("background").Bool() || request.Get("n").Int() > 1 || request.Get("audio").Exists() {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "The free model supports one foreground text generation per request.")
		return false
	}
	for _, modality := range request.Get("modalities").Array() {
		if modality.String() != "text" {
			h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "The free model supports text output only.")
			return false
		}
	}
	for _, tool := range request.Get("tools").Array() {
		switch tool.Get("type").String() {
		case "function", "custom":
		default:
			h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "The free model supports client-side function and custom tools only.")
			return false
		}
	}
	return true
}

func (h *OpenAIGatewayHandler) reserveOpenAITextBalance(c *gin.Context, apiKey *service.APIKey, subscription *service.UserSubscription, model string, estimate service.InflightEstimateRequest) (func(), error) {
	if apiKey.Group.UsesDailyFreeTokens(model) {
		// CheckBillingEligibility has already run, including its positive
		// balance threshold. This model does not reserve or debit dollars.
		return nil, nil
	}
	return reserveInflightBalance(c, h.billingCacheService, h.gatewayService, apiKey, subscription, estimate)
}

func (h *OpenAIGatewayHandler) beginDailyFreeTokenAttempt(c *gin.Context, apiKey *service.APIKey, model string, streamStarted bool) (context.Context, bool) {
	ctx, err := h.gatewayService.BeginDailyFreeTokenAttempt(c.Request.Context(), apiKey, model)
	if err == nil {
		return ctx, true
	}
	var quotaErr *service.DailyFreeTokenQuotaError
	if errors.As(err, &quotaErr) {
		resetSeconds := max(1, int(time.Until(quotaErr.ResetsAt).Seconds())+1)
		c.Header("X-Free-Tokens-Remaining", strconv.FormatInt(quotaErr.Remaining, 10))
		c.Header("X-Free-Tokens-Reset", quotaErr.ResetsAt.Format(time.RFC3339))
		if quotaErr.Remaining == 0 {
			c.Header("Retry-After", strconv.Itoa(resetSeconds))
		}
		h.handleStreamingAwareErrorWithCode(c, http.StatusTooManyRequests, "rate_limit_error", "daily_free_tokens_exceeded", quotaErr.Error(), streamStarted, false)
		return ctx, false
	}
	status, code, message, _ := billingErrorDetails(err)
	h.handleStreamingAwareError(c, status, code, message, streamStarted)
	return ctx, false
}
