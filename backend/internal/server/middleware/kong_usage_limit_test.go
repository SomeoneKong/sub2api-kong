//go:build unit

package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 订阅的日限额用完：Responses 端点回 Codex 认得的用量已用完，其他端点照旧。
func TestKongSubscriptionLimitOnResponsesIsUsageLimitReached(t *testing.T) {
	gin.SetMode(gin.TestMode)

	limit := 1.0
	group := &service.Group{
		ID: 42, Name: "sub", Status: service.StatusActive, Hydrated: true,
		SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: &limit,
	}
	user := &service.User{ID: 7, Role: service.RoleUser, Status: service.StatusActive, Balance: 10, Concurrency: 3}
	apiKey := &service.APIKey{ID: 100, UserID: user.ID, Key: "test-key", Status: service.StatusActive, User: user, Group: group}
	apiKey.GroupID = &group.ID
	apiKeyRepo := &stubApiKeyRepo{getByKey: func(ctx context.Context, key string) (*service.APIKey, error) {
		if key != apiKey.Key {
			return nil, service.ErrAPIKeyNotFound
		}
		clone := *apiKey
		return &clone, nil
	}}

	cfg := &config.Config{RunMode: config.RunModeStandard}
	now := time.Now()
	sub := &service.UserSubscription{
		ID: 55, UserID: user.ID, GroupID: group.ID, Status: service.SubscriptionStatusActive,
		ExpiresAt: now.Add(24 * time.Hour), DailyWindowStart: &now, DailyUsageUSD: 10,
	}
	subscriptionRepo := &stubUserSubscriptionRepo{
		getActive: func(ctx context.Context, userID, groupID int64) (*service.UserSubscription, error) {
			clone := *sub
			return &clone, nil
		},
		updateStatus:   func(ctx context.Context, subscriptionID int64, status string) error { return nil },
		activateWindow: func(ctx context.Context, id int64, dailyStart, periodicStart time.Time) error { return nil },
		resetDaily:     func(ctx context.Context, id int64, start time.Time) error { return nil },
		resetWeekly:    func(ctx context.Context, id int64, start time.Time) error { return nil },
		resetMonthly:   func(ctx context.Context, id int64, start time.Time) error { return nil },
	}
	subscriptionService := service.NewSubscriptionService(nil, subscriptionRepo, nil, nil, cfg)
	t.Cleanup(subscriptionService.Stop)
	router := newAuthTestRouter(service.NewAPIKeyService(apiKeyRepo, nil, nil, nil, nil, nil, cfg), subscriptionService, cfg)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	req.Header.Set("x-api-key", apiKey.Key)
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusTooManyRequests, w.Code)
	var body struct {
		Error struct {
			Type               string `json:"type"`
			Code               string `json:"code"`
			LimitWindowMinutes int    `json:"limit_window_minutes"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Equal(t, "usage_limit_reached", body.Error.Type)
	require.Equal(t, "USAGE_LIMIT_EXCEEDED", body.Error.Code) // 运维错误日志按它归为本地的业务限制
	require.Equal(t, 1440, body.Error.LimitWindowMinutes)

	for _, path := range []string{"/v1/messages", "/v1/files", "/files"} {
		w = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("x-api-key", apiKey.Key)
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusTooManyRequests, w.Code, path)
		require.Contains(t, w.Body.String(), "USAGE_LIMIT_EXCEEDED", path)
		require.NotContains(t, w.Body.String(), "usage_limit_reached", path)
	}
}

func TestKongAPIKeyQuotaExhaustedDoesNotRewriteFilesEndpoint(t *testing.T) {
	gin.SetMode(gin.TestMode)

	user := &service.User{ID: 8, Role: service.RoleUser, Status: service.StatusActive, Balance: 10, Concurrency: 3}
	apiKey := &service.APIKey{ID: 101, UserID: user.ID, Key: "quota-key", Status: service.StatusActive, User: user, Quota: 1.0, QuotaUsed: 1.0}
	apiKeyRepo := &stubApiKeyRepo{getByKey: func(ctx context.Context, key string) (*service.APIKey, error) {
		if key != apiKey.Key {
			return nil, service.ErrAPIKeyNotFound
		}
		clone := *apiKey
		return &clone, nil
	}}
	cfg := &config.Config{RunMode: config.RunModeStandard}
	router := newAuthTestRouter(service.NewAPIKeyService(apiKeyRepo, nil, nil, nil, nil, nil, cfg), nil, cfg)

	for _, path := range []string{"/v1/files", "/files"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("x-api-key", apiKey.Key)
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusTooManyRequests, w.Code, path)
		require.Contains(t, w.Body.String(), "insufficient_quota", path)
		require.NotContains(t, w.Body.String(), "usage_limit_reached", path)
	}
}
