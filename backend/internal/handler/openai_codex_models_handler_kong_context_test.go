//go:build unit

package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func kongCodexContextCatalogRequest(t *testing.T, handler *OpenAIGatewayHandler, group *service.Group, keyID int64, keyName, etag string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/models?client_version=0.144.0", nil)
	if etag != "" {
		c.Request.Header.Set("If-None-Match", etag)
	}
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{ID: keyID, Name: keyName, GroupID: &group.ID, Group: group})
	handler.CodexModels(c)
	return recorder
}

// 四个写出点都按 key ID 取设置：同组、同名的两把 key，只有配了设置的那把改用官方窗口；改名不影响；正文变了旧 ETag 拿到新正文。
func TestKongCodexContextAppliesPerKeyOnEveryCatalogPath(t *testing.T) {
	skipUnlessKongDefaultContextWindowRatio(t)
	const configuredKey, otherKey = int64(16), int64(13)

	mapped := kongContextWindowAPIKeyAccount()
	mapped.Credentials["model_mapping"] = map[string]any{"glm-5.3": "glm-5.3"}
	oauth := kongCatalogOAuthAccount(2, nil)

	used := time.Now().Add(-time.Minute)
	archived := []service.Account{kongCatalogOAuthAccount(1, &used), kongCatalogOAuthAccount(2, &used)}

	for name, build := range map[string]func(t *testing.T) (*OpenAIGatewayHandler, *service.OpenAIGatewayService, *service.Group, string){
		"调度循环": func(t *testing.T) (*OpenAIGatewayHandler, *service.OpenAIGatewayService, *service.Group, string) {
			h, g := newKongContextWindowAPIKeyHandler([]service.Account{kongContextWindowAPIKeyAccount()})
			return h, g, &service.Group{ID: 71, Platform: service.PlatformOpenAI}, "gpt-5.6-sol"
		},
		"固定账号": func(t *testing.T) (*OpenAIGatewayHandler, *service.OpenAIGatewayService, *service.Group, string) {
			h, g := newKongContextWindowAPIKeyHandler([]service.Account{kongContextWindowAPIKeyAccount()})
			return h, g, &service.Group{ID: 72, Platform: service.PlatformOpenAI,
				CodexModelsManifestConfig: service.GroupCodexModelsManifestConfig{Enabled: true, AccountIDs: []int64{1}}}, "gpt-5.6-sol"
		},
		"分组配置": func(t *testing.T) (*OpenAIGatewayHandler, *service.OpenAIGatewayService, *service.Group, string) {
			h, g := newKongContextWindowAPIKeyHandler([]service.Account{mapped, oauth})
			return h, g, &service.Group{ID: 73, Platform: service.PlatformOpenAI}, "gpt-5.6-sol"
		},
		"版本存档": func(t *testing.T) (*OpenAIGatewayHandler, *service.OpenAIGatewayService, *service.Group, string) {
			h, _ := newKongCatalogHandler(t, archived, archived, &kongCatalogHandlerFetches{body: kongContextWindowUpstreamBody})
			return h, h.gatewayService, &service.Group{ID: 74, Platform: service.PlatformOpenAI}, "gpt-5.6-sol"
		},
	} {
		t.Run(name, func(t *testing.T) {
			handler, gateway, group, slug := build(t)
			repo := &kongCodexContextSettingsRepo{rows: map[int64]service.KongCodexContextSettings{configuredKey: {ExpandContext: false}}}
			gateway.SetKongCodexContext(service.NewKongCodexContextStore(repo))

			other := kongCodexContextCatalogRequest(t, handler, group, otherKey, "same", "")
			require.Equal(t, http.StatusOK, other.Code, other.Body.String())
			window, _ := kongCodexContextWindowOf(t, other.Body.Bytes(), slug)
			require.Equal(t, float64(872000), window, "没设置的 key 照旧扩大窗口")

			mine := kongCodexContextCatalogRequest(t, handler, group, configuredKey, "same", other.Header().Get("ETag"))
			require.Equal(t, http.StatusOK, mine.Code, "别的 key 的 ETag 换不来 304")
			window, _ = kongCodexContextWindowOf(t, mine.Body.Bytes(), slug)
			require.Equal(t, float64(272000), window, "配了设置的 key 用官方窗口")
			require.Equal(t, http.StatusNotModified,
				kongCodexContextCatalogRequest(t, handler, group, configuredKey, "renamed", mine.Header().Get("ETag")).Code, "改名不影响设置")
		})
	}
}

type kongCodexContextCancelRepo struct {
	kongCodexContextSettingsRepo
	cancel context.CancelFunc
}

func (r *kongCodexContextCancelRepo) GetKongCodexContext(ctx context.Context, _ int64) (*service.KongCodexContextSettings, error) {
	r.cancel()
	<-ctx.Done()
	return nil, ctx.Err()
}

// 读设置期间客户端断开：四个写出点共用的收尾不再写响应；只是读设置失败时目录照常下发。
func TestKongCodexContextWriteSkipsGoneClient(t *testing.T) {
	handler, gateway := newKongContextWindowAPIKeyHandler([]service.Account{kongContextWindowAPIKeyAccount()})
	key := &service.APIKey{ID: 16}
	write := func(ctx context.Context) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil).WithContext(ctx)
		body := []byte(kongContextWindowUpstreamBody)
		c.Set(string(middleware2.ContextKeyAPIKey), key)
		handler.writeCodexModelsResponse(c, nil, &service.OpenAIModelsResponse{Body: body, ETag: service.CodexModelsManifestETag(body)})
		return recorder
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gateway.SetKongCodexContext(service.NewKongCodexContextStore(&kongCodexContextCancelRepo{cancel: cancel}))
	require.Zero(t, write(ctx).Body.Len())

	gateway.SetKongCodexContext(service.NewKongCodexContextStore(&kongCodexContextSettingsRepo{err: context.DeadlineExceeded}))
	require.NotZero(t, write(context.Background()).Body.Len())
}
