//go:build unit

package handler

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 走完整的 /v1/responses 入口与错误日志中间件。
func TestKongOutputReview_OpsErrorLog(t *testing.T) {
	const blockedSSE = "event: response.created\n" + `data: {"type":"response.created","response":{"id":"r"}}` + "\n\n" +
		"event: response.failed\n" + `data: {"type":"response.failed","response":{"id":"r","status":"failed","extra":"PAD","error":{"code":"invalid_request_error","message":"Request blocked.","param":null,"type":"invalid_request_error"}}}` + "\n\n"
	gin.SetMode(gin.TestMode)
	run := func(t *testing.T, streams ...string) (*httptest.ResponseRecorder, *service.OpsInsertErrorLogInput) {
		t.Helper()
		setupOpsErrorLogTestQueue(t, 4)
		account := func(id int64) service.Account {
			return service.Account{ID: id, Name: "review", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive,
				Schedulable: true, Concurrency: 1, Priority: int(id), Credentials: map[string]any{"access_token": "t"}, Extra: map[string]any{"openai_passthrough": true}}
		}
		upstream := &openAIPassthroughKeepaliveUpstream{}
		for _, s := range streams {
			upstream.responses = append(upstream.responses, &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(s))})
		}
		cfg := &config.Config{RunMode: config.RunModeSimple}
		cfg.Gateway.MaxAccountSwitches = 2
		gatewayService := service.NewOpenAIGatewayService(openAIImagesFailoverAccountRepo{accounts: []service.Account{account(1), account(2)}},
			nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, nil, nil, upstream, nil, nil, nil, nil, nil, nil, nil, nil)
		billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
		t.Cleanup(billing.Stop)
		h := NewOpenAIGatewayHandler(gatewayService, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)

		router := gin.New()
		router.Use(OpsErrorLoggerMiddleware(service.NewOpsService(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)))
		router.POST("/v1/responses", func(c *gin.Context) {
			groupID := int64(3137)
			c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{ID: 99, GroupID: &groupID, Group: &service.Group{ID: groupID, Platform: service.PlatformOpenAI}, User: &service.User{ID: 102}})
			c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 102})
			h.Responses(c)
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(`{"model":"gpt-6.3-astra","stream":true,"reasoning":{"effort":"disabled"},"input":"hello"}`)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("session_id", "sess-ops")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, int64(1), OpsErrorLogQueueLength())
		return rec, (<-opsErrorLogQueue).entry
	}
	events := func(t *testing.T, entry *service.OpsInsertErrorLogInput) []*service.OpsUpstreamErrorEvent {
		t.Helper()
		require.NotNil(t, entry.UpstreamErrorsJSON)
		out, err := service.ParseOpsUpstreamErrors(*entry.UpstreamErrorsJSON)
		require.NoError(t, err)
		return out
	}

	// 终止帧无论大小，上游返回的确定性客户端错误均归为 400，且记录与提示两边都要保留。
	for name, tc := range map[string]struct{ pad, status int }{"small": {10, http.StatusBadRequest}, "over 16 KB": {40 << 10, http.StatusBadRequest}} {
		t.Run(name, func(t *testing.T) {
			rec, entry := run(t, strings.Replace(blockedSSE, "PAD", strings.Repeat("x", tc.pad), 1))
			require.Contains(t, rec.Body.String(), "Request blocked.")
			require.Greater(t, rec.Body.Len(), tc.pad, "填充要真的转发出去，日志才会截断")
			require.Equal(t, tc.status, entry.StatusCode)
			require.Equal(t, "Request blocked.", entry.ErrorMessage)
			list := events(t, entry)
			require.Len(t, list, 1)
			require.Equal(t, "Request blocked.", list[0].Message)
			require.Equal(t, int64(1), list[0].AccountID)
			require.Equal(t, "sess-ops", list[0].Kong.SessionID)
			require.Equal(t, "persistent", list[0].Kong.Effort)
			require.Equal(t, "failed", list[0].Kong.Review.Fin)
		})
	}

	t.Run("switch account then succeed", func(t *testing.T) {
		rec, entry := run(t, openAIPassthroughKeepaliveOverloadedSSE, openAIPassthroughKeepaliveSuccessSSE)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), "resp_passthrough_ok")
		list := events(t, entry)
		require.Len(t, list, 1, "一次失败的尝试只有一条")
		require.Equal(t, int64(1), list[0].AccountID)
		require.Equal(t, "error", list[0].Kong.Review.Fin)
	})
}
