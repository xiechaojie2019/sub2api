package handler

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestChargeVideoValidatesRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const validBody = `{"model":"video-example","duration_seconds":5,"resolution":"720p"}`
	groupID := int64(1)
	key := &service.APIKey{
		GroupID: &groupID,
		Group:   &service.Group{Platform: service.PlatformOpenAI},
		User:    &service.User{},
	}
	tests := []struct {
		name    string
		headers []string
		body    string
		status  int
		message string
	}{
		{"missing idempotency key", nil, validBody, http.StatusBadRequest, "Idempotency-Key"},
		{"blank idempotency key", []string{"   "}, validBody, http.StatusBadRequest, "Idempotency-Key"},
		{"duplicate idempotency key", []string{"job-1", "job-2"}, validBody, http.StatusBadRequest, "Idempotency-Key"},
		{"missing field", []string{"job-1"}, `{"model":"video-example","resolution":"720p"}`, http.StatusBadRequest, "integer duration_seconds"},
		{"fractional duration", []string{"job-1"}, `{"model":"video-example","duration_seconds":5.5,"resolution":"720p"}`, http.StatusBadRequest, "integer duration_seconds"},
		{"null resolution", []string{"job-1"}, `{"model":"video-example","duration_seconds":5,"resolution":null}`, http.StatusBadRequest, "integer duration_seconds"},
		{"trailing JSON", []string{"job-1"}, validBody + `{}`, http.StatusBadRequest, "integer duration_seconds"},
		{"invalid resolution", []string{"job-1"}, `{"model":"video-example","duration_seconds":5,"resolution":"4K"}`, http.StatusBadRequest, "INVALID_VIDEO_RESOLUTION"},
		{"valid request reaches service", []string{"job-1"}, validBody, http.StatusServiceUnavailable, "VIDEO_CHARGE_UNAVAILABLE"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, service.VideoChargeEndpoint, strings.NewReader(tt.body))
			c.Set(string(middleware.ContextKeyAPIKey), key)
			for _, value := range tt.headers {
				c.Request.Header.Add("Idempotency-Key", value)
			}

			(&OpenAIGatewayHandler{gatewayService: &service.OpenAIGatewayService{}}).ChargeVideo(c)

			require.Equal(t, tt.status, w.Code)
			require.Contains(t, w.Body.String(), tt.message)
		})
	}
}

func TestVideoChargeServiceErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name   string
		err    error
		status int
		body   string
	}{
		{
			"wrapped application error", infraerrors.Forbidden("MODEL_NOT_ALLOWED", "Model is not allowed"), http.StatusForbidden,
			`{"error":{"type":"permission_error","code":"MODEL_NOT_ALLOWED","message":"Model is not allowed"}}`,
		},
		{
			"billing fingerprint conflict", service.ErrUsageBillingRequestConflict, http.StatusConflict,
			`{"error":{"type":"invalid_request_error","code":"IDEMPOTENCY_KEY_CONFLICT","message":"Idempotency-Key was already used for different video charge parameters"}}`,
		},
		{
			"insufficient balance", service.ErrInsufficientBalance, http.StatusForbidden,
			`{"error":{"type":"permission_error","code":"INSUFFICIENT_BALANCE","message":"insufficient balance"}}`,
		},
		{
			"unexpected service error", errors.New("database internal detail"), http.StatusInternalServerError,
			`{"error":{"type":"api_error","message":"internal error"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			writeVideoChargeError(c, fmt.Errorf("settle video: %w", tt.err))
			require.Equal(t, tt.status, w.Code)
			require.JSONEq(t, tt.body, w.Body.String())
		})
	}
}
