//go:build unit

package handler

import (
	"bytes"
	"context"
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

type kongPersistentSwitchAccountRepo struct {
	openAIImagesFailoverAccountRepo
}

func (r kongPersistentSwitchAccountRepo) ListModelAvailabilityCandidates(context.Context, *int64, []string, bool) ([]service.Account, error) {
	return r.accounts, nil
}

// 走完整的 /v1/responses 入口：persistent 只落到接的账号；全都不接时直接说明原因，不发上游、不降档。
func TestKongPersistentSwitch_ResponsesEntry(t *testing.T) {
	gin.SetMode(gin.TestMode)
	run := func(t *testing.T, effort string, secondAccepts bool) (*httptest.ResponseRecorder, []int64) {
		t.Helper()
		account := func(id int64, accepts bool) service.Account {
			return service.Account{
				ID: id, Name: "persistent-switch", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Status: service.StatusActive, Schedulable: true, Concurrency: 1, Priority: int(id),
				Credentials: map[string]any{"access_token": "test-token"},
				Extra:       map[string]any{"openai_passthrough": true, service.KongPersistentEnabledExtraKey: accepts},
			}
		}
		upstream := &openAIPassthroughKeepaliveUpstream{responses: []*http.Response{{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader(openAIPassthroughKeepaliveSuccessSSE)),
		}}}
		cfg := &config.Config{RunMode: config.RunModeSimple}
		gatewayService := service.NewOpenAIGatewayService(
			kongPersistentSwitchAccountRepo{openAIImagesFailoverAccountRepo{accounts: []service.Account{account(1, false), account(2, secondAccepts)}}},
			nil, nil, nil, nil, nil, nil, cfg,
			nil, nil, nil, nil, nil, upstream, nil, nil, nil, nil, nil, nil, nil, nil,
		)
		billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
		t.Cleanup(billing.Stop)
		h := NewOpenAIGatewayHandler(gatewayService, service.NewConcurrencyService(nil), billing,
			service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/openai/v1/responses",
			bytes.NewReader([]byte(`{"model":"gpt-6.3-astra","stream":true,"reasoning":{"effort":"`+effort+`"},"input":"hello"}`)))
		c.Request.Header.Set("Content-Type", "application/json")
		groupID := int64(3136)
		c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
			ID: 98, GroupID: &groupID, Group: &service.Group{ID: groupID, Platform: service.PlatformOpenAI}, User: &service.User{ID: 101},
		})
		c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 101})
		h.Responses(c)
		return rec, upstream.callIDs()
	}

	rec, calls := run(t, "max", false)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []int64{1}, calls, "其他档位不受开关影响")

	rec, calls = run(t, "disabled", true)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []int64{2}, calls, "persistent 只落到接的账号")

	rec, calls = run(t, "disabled", false)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), service.KongPersistentDisabledMessage)
	require.Empty(t, calls)
}
