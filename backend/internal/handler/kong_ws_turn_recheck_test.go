//go:build unit

package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// kongWSRecheckAccountRepo 只有一个账号，可以在请求中途关掉它的调度。
type kongWSRecheckAccountRepo struct {
	service.AccountRepository
	mu      sync.Mutex
	account service.Account
}

func (r *kongWSRecheckAccountRepo) stop() {
	r.mu.Lock()
	r.account.Schedulable = false
	r.mu.Unlock()
}

func (r *kongWSRecheckAccountRepo) GetByID(_ context.Context, id int64) (*service.Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id != r.account.ID {
		return nil, service.ErrAccountNotFound
	}
	account := r.account
	return &account, nil
}

func (r *kongWSRecheckAccountRepo) list() ([]service.Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.account.Schedulable {
		return nil, nil
	}
	return []service.Account{r.account}, nil
}

func (r *kongWSRecheckAccountRepo) ListSchedulableByPlatform(context.Context, string) ([]service.Account, error) {
	return r.list()
}

func (r *kongWSRecheckAccountRepo) ListSchedulableByGroupIDAndPlatform(context.Context, int64, string) ([]service.Account, error) {
	return r.list()
}

type kongWSRecheckUpstream struct {
	service.HTTPUpstream
	calls atomic.Int32
}

func (u *kongWSRecheckUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.calls.Add(1)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_recheck\",\"model\":\"gpt-6.2-sol\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")),
		Request: req,
	}, nil
}

// 账号在后续轮开始前、或在这一轮等用户槽期间被停调：都要求客户端重连，不再把这一轮送给它，开始前就停调的不去排用户槽；
// 账号没变时照常送出。
func TestKongWSTurnRechecksAccountAfterUserSlotWait(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, stopAt := range []string{"等待期间", "开始之前", "不停"} {
		t.Run(stopAt, func(t *testing.T) {
			groupID := int64(4302)
			repo := &kongWSRecheckAccountRepo{account: service.Account{
				ID: 9961, Name: "kong-ws-recheck", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Status: service.StatusActive, Schedulable: true, Concurrency: 5, Priority: 1,
				Credentials: map[string]any{"access_token": "oauth-test", "chatgpt_account_id": "acct-recheck"},
				Extra:       map[string]any{"openai_oauth_responses_websockets_v2_mode": service.OpenAIWSIngressModeHTTPBridge},
			}}
			upstream := &kongWSRecheckUpstream{}

			cfg := &config.Config{RunMode: config.RunModeSimple}
			cfg.Default.RateMultiplier = 1
			cfg.Gateway.OpenAIWS.Enabled = true
			cfg.Gateway.OpenAIWS.OAuthEnabled = true
			cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
			cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
			cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
			cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 3

			billingCache := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billingCache.Stop)
			gateway := service.NewOpenAIGatewayService(
				repo, nil, nil, nil, nil, nil, nil, cfg, nil, nil,
				service.NewBillingService(cfg, nil), service.NewRateLimitService(repo, nil, cfg, nil, nil), billingCache, upstream,
				&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil,
			)

			// 第 1 次给首轮；第 2 次遇忙，第 3 次放行第二轮。
			var attempts, userHeld, accountHeld atomic.Int32
			cache := &concurrencyCacheMock{
				acquireUserSlotFn: func(context.Context, int64, int, string) (bool, error) {
					if attempts.Add(1) == 2 {
						if stopAt == "等待期间" {
							repo.stop()
						}
						return false, nil
					}
					userHeld.Add(1)
					return true, nil
				},
				acquireAccountSlotFn: func(context.Context, int64, int, string) (bool, error) {
					accountHeld.Add(1)
					return true, nil
				},
			}
			handler := &OpenAIGatewayHandler{
				gatewayService:      gateway,
				billingCacheService: billingCache,
				apiKeyService:       &service.APIKeyService{},
				concurrencyHelper:   NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatNone, time.Second),
				maxAccountSwitches:  1,
			}
			apiKey := &service.APIKey{
				ID: 1961, GroupID: &groupID,
				User:  &service.User{ID: 1861, Status: service.StatusActive},
				Group: &service.Group{ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive},
			}
			router := gin.New()
			router.Use(func(c *gin.Context) {
				c.Set(string(middleware.ContextKeyAPIKey), apiKey)
				c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.User.ID, Concurrency: 1})
				c.Next()
			})
			router.GET("/openai/v1/responses", handler.ResponsesWebSocket)
			server := httptest.NewServer(router)
			t.Cleanup(server.Close)

			conn := dialOpenAIWSUserSlotTestClient(t, "ws"+strings.TrimPrefix(server.URL, "http")+"/openai/v1/responses")
			message := `{"type":"response.create","model":"gpt-6.2-sol","input":[{"role":"user","content":"hi"}]}`
			writeOpenAIWSUserSlotTestMessage(t, conn, message)
			event, err := readOpenAIWSUserSlotTestEvent(conn)
			require.NoError(t, err)
			require.Equal(t, "response.completed", gjson.GetBytes(event, "type").String(), string(event))

			if stopAt == "开始之前" {
				repo.stop()
			}
			writeOpenAIWSUserSlotTestMessage(t, conn, message)
			event, err = readOpenAIWSUserSlotTestEvent(conn)
			if stopAt == "不停" {
				require.NoError(t, err)
				require.Equal(t, "response.completed", gjson.GetBytes(event, "type").String(), string(event))
				require.Equal(t, int32(2), upstream.calls.Load())
				return
			}
			require.Equal(t, coderws.StatusTryAgainLater, coderws.CloseStatus(err), "got %v", err)
			require.ErrorContains(t, err, "no longer eligible")
			require.Equal(t, int32(1), upstream.calls.Load(), "停调之后的这一轮不该到上游")
			if stopAt == "开始之前" {
				require.Equal(t, int32(1), attempts.Load(), "已停调的不该再去抢用户槽")
			}
			require.Eventually(t, func() bool {
				return atomic.LoadInt32(&cache.releaseUserCalled) == userHeld.Load() && atomic.LoadInt32(&cache.releaseAccountCalled) == accountHeld.Load()
			}, 3*time.Second, 10*time.Millisecond, "取得的槽都要释放")
		})
	}
}
