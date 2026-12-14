//go:build unit

package handler

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/internal/testutil"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// queueFullConcurrencyCache：账号 1 的并发占满。waiting 依次给出选号时看到的排队数，用完后重复最后一个；登记排队总是失败，
// 相当于选号之后名额被并发请求占掉。
type queueFullConcurrencyCache struct {
	testutil.StubConcurrencyCache
	waiting    []int
	reads      atomic.Int32
	increments atomic.Int32
}

func (c *queueFullConcurrencyCache) AcquireAccountSlot(_ context.Context, accountID int64, _ int, _ string) (bool, error) {
	return accountID != 1, nil
}

func (c *queueFullConcurrencyCache) GetAccountWaitingCount(_ context.Context, accountID int64) (int, error) {
	if accountID != 1 {
		return 0, nil
	}
	n := int(c.reads.Add(1)) - 1
	return c.waiting[min(n, len(c.waiting)-1)], nil
}

func (c *queueFullConcurrencyCache) IncrementAccountWaitCount(context.Context, int64, int) (bool, error) {
	c.increments.Add(1)
	return false, nil
}

// queueFullStickyCache：会话绑定在账号 1，记下之后写过的绑定值（响应归属等其他绑定也经过这里）。
type queueFullStickyCache struct {
	stickyWritebackCache
	bound map[string]int64
}

func (s *queueFullStickyCache) GetSessionAccountID(context.Context, int64, string) (int64, error) {
	return 1, nil
}

func (s *queueFullStickyCache) SetSessionAccountID(_ context.Context, _ int64, key string, value int64, _ time.Duration) error {
	s.bound[key] = value
	return nil
}

func (s *queueFullStickyCache) CompareAndBindSessionAccountID(_ context.Context, _ int64, key string, value int64, _ []int64, _ time.Duration) (bool, error) {
	s.bound[key] = value
	return true, nil
}

func TestOpenAIResponsesQueueFullAfterSelection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	run := func(t *testing.T, cache *queueFullConcurrencyCache) (*httptest.ResponseRecorder, *openAIPassthroughKeepaliveUpstream, *queueFullStickyCache) {
		t.Helper()
		account := func(id int64) service.Account {
			return service.Account{ID: id, Name: "queue", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive,
				Schedulable: true, Concurrency: 1, Priority: 1, Credentials: map[string]any{"access_token": "t"}, Extra: map[string]any{"openai_passthrough": true}}
		}
		upstream := &openAIPassthroughKeepaliveUpstream{responses: []*http.Response{{StatusCode: http.StatusOK,
			Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(openAIPassthroughKeepaliveSuccessSSE))}}}
		cfg := &config.Config{RunMode: config.RunModeSimple}
		cfg.Gateway.MaxAccountSwitches = 2
		cfg.Gateway.Scheduling = config.GatewaySchedulingConfig{LoadBatchEnabled: true, StickySessionMaxWaiting: 3, StickySessionWaitTimeout: time.Second,
			FallbackWaitTimeout: time.Second, FallbackMaxWaiting: 10}
		sticky := &queueFullStickyCache{bound: map[string]int64{}}
		concurrency := service.NewConcurrencyService(cache)
		gatewayService := service.NewOpenAIGatewayService(openAIImagesFailoverAccountRepo{accounts: []service.Account{account(1), account(2)}},
			nil, nil, nil, nil, nil, sticky, cfg, nil, concurrency, nil, nil, nil, upstream, nil, nil, nil, nil, nil, nil, nil, nil)
		billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
		t.Cleanup(billing.Stop)
		h := NewOpenAIGatewayHandler(gatewayService, concurrency, billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(`{"model":"gpt-6.3-astra","stream":true,"input":"hello"}`)))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Header.Set("session_id", "sess-queue-full")
		groupID := int64(3141)
		c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{ID: 99, GroupID: &groupID, Group: &service.Group{ID: groupID, Platform: service.PlatformOpenAI}, User: &service.User{ID: 102}})
		c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 102, Concurrency: 1})
		h.Responses(c)
		return rec, upstream, sticky
	}

	t.Run("spills over once the queue is seen full", func(t *testing.T) {
		cache := &queueFullConcurrencyCache{waiting: []int{2, 3}}
		rec, upstream, sticky := run(t, cache)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "resp_passthrough_ok")
		require.Equal(t, []int64{2}, upstream.callIDs())
		for key := range sticky.bound {
			require.Regexp(t, `^openai:(response|http-response-owner):`, key, "溢出是临时的，会话仍绑定原账号")
		}
		require.EqualValues(t, 1, cache.increments.Load())
	})

	t.Run("gives up after a bounded number of retries", func(t *testing.T) {
		cache := &queueFullConcurrencyCache{waiting: []int{2}}
		rec, upstream, sticky := run(t, cache)
		require.Equal(t, http.StatusTooManyRequests, rec.Code)
		require.Contains(t, rec.Body.String(), "Too many pending requests")
		require.Empty(t, upstream.callIDs())
		require.Empty(t, sticky.bound)
		require.EqualValues(t, maxAccountQueueFullRetries+1, cache.increments.Load())
	})
}
