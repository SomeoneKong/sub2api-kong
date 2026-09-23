//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
)

// 调度入口上的会话上限：续接与 guardian 亲和放行登记；guardian 回退不带哈希进入旧版选号时仍按请求自己的会话计数。

func kongSessionSchedulerAccount(id int64, groupID int64, priority, maxSessions int) Account {
	a := kongSessionOAuth(id, priority, maxSessions)
	a.Concurrency = 1
	a.GroupIDs = []int64{groupID}
	a.Credentials = map[string]any{"plan_type": "team"}
	return a
}

func kongSessionSchedulerService(accounts []Account, bindings map[string]int64, cfg *config.Config) (*OpenAIGatewayService, *kongFakeSessionCache) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	cfg.Gateway.Scheduling.LoadBatchEnabled = true // 会话上限只挂在批量加载开启时的三层上
	acquire := make(map[int64]bool, len(accounts))
	for _, a := range accounts {
		acquire[a.ID] = true
	}
	svc := &OpenAIGatewayService{
		accountRepo:        schedulerGroupAwareOpenAIAccountRepo{schedulerTestOpenAIAccountRepo{accounts: accounts}},
		cache:              &schedulerTestGatewayCache{sessionBindings: bindings},
		cfg:                cfg,
		rateLimitService:   newOpenAIAdvancedSchedulerRateLimitService("false"),
		concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{acquireResults: acquire}),
	}
	cache := newKongFakeSessionCache(time.Now)
	svc.SetKongSessionLimitCache(cache)
	return svc, cache
}

func TestKongSessionGuardianParentAffinityPassesThrough(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	parentID := "55555555-5555-4555-8555-555555555555"
	groupID := int64(103001)
	svc, cache := kongSessionSchedulerService([]Account{
		kongSessionSchedulerAccount(39101, groupID, 10, 1),
		kongSessionSchedulerAccount(39102, groupID, 0, 1),
	}, map[string]int64{"openai:" + DeriveSessionHashFromSeed(parentID): 39101}, nil)
	cache.put(39101, "other")

	ctx := guardianAffinityTestContext(t, codexAutoReviewModel, "guardian", parentID, "")
	selection, decision, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", "child-session", codexAutoReviewModel, nil, OpenAIUpstreamTransportAny, false)
	if err != nil || selection == nil || selection.Account.ID != 39101 || decision.Layer != openAIAccountScheduleLayerGuardianParent {
		t.Fatalf("应跟随父会话的账号：selection=%+v decision=%+v err=%v", selection, decision, err)
	}
	if !cache.has(39101, "child-session") {
		t.Fatalf("guardian 亲和放行登记，允许超过上限：%v", cache.sessions)
	}
}

func TestKongSessionGuardianFallbackCountsOwnSession(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	parentID := "66666666-6666-4666-8666-666666666666"
	parentHash := DeriveSessionHashFromSeed(parentID)
	groupID, otherGroupID := int64(103011), int64(103012)
	svc, cache := kongSessionSchedulerService([]Account{
		kongSessionSchedulerAccount(39111, otherGroupID, 0, 0),
		kongSessionSchedulerAccount(39112, groupID, 0, 1),
		kongSessionSchedulerAccount(39113, groupID, 5, 1),
	}, map[string]int64{"openai:" + parentHash: 39111}, nil)
	cache.put(39112, "other")

	// 请求自己的会话哈希与父会话相同时，为保住父绑定，旧版选号收到的是空哈希。
	ctx := guardianAffinityTestContext(t, codexAutoReviewModel, "guardian", parentID, "")
	selection, _, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", parentHash, codexAutoReviewModel, nil, OpenAIUpstreamTransportAny, false)
	if err != nil || selection == nil {
		t.Fatalf("selection=%+v err=%v", selection, err)
	}
	if selection.Account.ID != 39113 || !cache.has(39113, parentHash) {
		t.Fatalf("回退仍按请求自己的会话计数，应避开满额的 39112：got %d sessions=%v", selection.Account.ID, cache.sessions)
	}
}

func TestKongSessionPreviousResponsePassesThrough(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	ctx := context.Background()
	groupID := int64(103021)
	cfg := &config.Config{}
	cfg.Gateway.OpenAIWS.Enabled = true
	cfg.Gateway.OpenAIWS.OAuthEnabled = true
	cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
	cfg.Gateway.OpenAIWS.StickyResponseIDTTLSeconds = 3600
	bound := kongSessionSchedulerAccount(39121, groupID, 5, 1)
	bound.Extra["openai_oauth_responses_websockets_v2_enabled"] = true // OAuth 的续接状态在 WSv2 会话上
	svc, cache := kongSessionSchedulerService([]Account{bound, kongSessionSchedulerAccount(39122, groupID, 0, 1)}, nil, cfg)
	cache.put(39121, "other")
	if err := svc.getOpenAIWSStateStore().BindResponseAccount(ctx, groupID, "resp_kong_prev", 39121, time.Hour); err != nil {
		t.Fatal(err)
	}

	selection, decision, err := svc.SelectAccountWithScheduler(ctx, &groupID, "resp_kong_prev", "s-prev", "gpt-5.1", nil, OpenAIUpstreamTransportAny, false)
	if err != nil || selection == nil || selection.Account.ID != 39121 || decision.Layer != openAIAccountScheduleLayerPreviousResponse {
		t.Fatalf("应按 previous_response_id 续接：selection=%+v decision=%+v err=%v", selection, decision, err)
	}
	if !cache.has(39121, "s-prev") {
		t.Fatalf("续接放行登记，允许超过上限：%v", cache.sessions)
	}
}

// 传输不兼容的候选（例如只走 HTTP 的账号被 WS 探测选中后在外层被拒绝）不得提前登记会话，
// 否则后续同会话回退 HTTP 时会被误判已满 max_sessions。
func TestKongSessionRejectedWSCandidateDoesNotPolluteHTTPFallback(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	ctx := context.Background()
	groupID := int64(103031)

	makeAccounts := func() []Account {
		a := kongSessionSchedulerAccount(39131, groupID, 0, 1)
		if a.Extra == nil {
			a.Extra = map[string]any{}
		}
		a.Extra["openai_oauth_responses_websockets_v2_enabled"] = false
		b := kongSessionSchedulerAccount(39132, groupID, 5, 0)
		if b.Extra == nil {
			b.Extra = map[string]any{}
		}
		b.Extra["openai_oauth_responses_websockets_v2_enabled"] = false
		return []Account{a, b}
	}

	wsCfg := func() *config.Config {
		cfg := &config.Config{}
		cfg.Gateway.Scheduling.LoadBatchEnabled = true
		cfg.Gateway.OpenAIWS.Enabled = true
		cfg.Gateway.OpenAIWS.OAuthEnabled = true
		cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
		return cfg
	}

	t.Run("layer2_batch_and_http_fallback", func(t *testing.T) {
		svc, cache := kongSessionSchedulerService(makeAccounts(), nil, wsCfg())
		_, _, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", "sess-ws", "gpt-5.4", nil, OpenAIUpstreamTransportResponsesWebsocketV2, false)
		if err == nil {
			t.Fatalf("两个账号都关了 WS，WS 探测应失败")
		}
		if cache.has(39131, "sess-ws") || cache.has(39132, "sess-ws") {
			t.Fatalf("被拒的 WS 候选不应登记会话：%v", cache.sessions)
		}
		// 后续同会话回退 HTTP，优先级更高的 39131 仍应接住。
		sel, _, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", "sess-ws", "gpt-5.4", nil, OpenAIUpstreamTransportHTTPSSE, false)
		if err != nil || sel == nil || sel.Account.ID != 39131 {
			t.Fatalf("HTTP 回退应选高优先级 39131：sel=%+v err=%v", sel, err)
		}
		if sel.ReleaseFunc != nil {
			sel.ReleaseFunc()
		}
		if !cache.has(39131, "sess-ws") {
			t.Fatalf("HTTP 真正选中后应登记会话：%v", cache.sessions)
		}
	})

	t.Run("layer1_sticky_hit_rejected_by_ws", func(t *testing.T) {
		svc, cache := kongSessionSchedulerService(makeAccounts(), map[string]int64{"openai:sess-sticky": 39131}, wsCfg())
		_, _, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", "sess-sticky", "gpt-5.4", nil, OpenAIUpstreamTransportResponsesWebsocketV2, false)
		if err == nil {
			t.Fatalf("WS 探测应失败")
		}
		if cache.has(39131, "sess-sticky") {
			t.Fatalf("Layer 1 粘性命中但 WS 不兼容，不应提前登记会话：%v", cache.sessions)
		}
	})

	t.Run("layer2_load_failed_rejected_by_ws", func(t *testing.T) {
		svc, cache := kongSessionSchedulerService(makeAccounts(), nil, wsCfg())
		svc.concurrencyService = NewConcurrencyService(schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{39131: true, 39132: true},
			loadBatchErr:   context.DeadlineExceeded,
		})
		_, _, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", "sess-loaderr", "gpt-5.4", nil, OpenAIUpstreamTransportResponsesWebsocketV2, false)
		if err == nil {
			t.Fatalf("WS 探测应失败")
		}
		if cache.has(39131, "sess-loaderr") || cache.has(39132, "sess-loaderr") {
			t.Fatalf("负载读取失败分支被拒的 WS 候选不应登记会话：%v", cache.sessions)
		}
	})

	t.Run("layer3_fallback_wait_rejected_by_ws", func(t *testing.T) {
		svc, cache := kongSessionSchedulerService(makeAccounts(), nil, wsCfg())
		svc.concurrencyService = NewConcurrencyService(schedulerTestConcurrencyCache{
			acquireResults: map[int64]bool{39131: false, 39132: false},
			loadMap: map[int64]*AccountLoadInfo{
				39131: {AccountID: 39131, CurrentConcurrency: 1, LoadRate: 100},
				39132: {AccountID: 39132, CurrentConcurrency: 1, LoadRate: 100},
			},
		})
		_, _, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", "sess-wait", "gpt-5.4", nil, OpenAIUpstreamTransportResponsesWebsocketV2, false)
		if err == nil {
			t.Fatalf("WS 探测应失败")
		}
		if cache.has(39131, "sess-wait") || cache.has(39132, "sess-wait") {
			t.Fatalf("Layer 3 等待计划被拒的 WS 候选不应登记会话：%v", cache.sessions)
		}
	})

	t.Run("existing_session_not_refreshed_by_liveness_on_rejected_ws", func(t *testing.T) {
		clock := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		svc, cache := kongSessionSchedulerService(makeAccounts(), map[string]int64{"openai:sess-live": 39131}, wsCfg())
		cache.now = func() time.Time { return clock }
		l := newKongRequestLiveness(nil, svc, func() time.Time { return clock }, time.Hour)
		svc.concurrencyService.SetKongRequestLiveness(l)
		svc.SetKongRequestLiveness(l)

		// t0：账号 39131 上已有一次旧 HTTP 请求登记的会话 sess-live。
		t0 := clock
		cache.put(39131, "sess-live")

		// t0 + 10m：同会话探测 WS，39131 抢槽后因传输不兼容被拒绝，释放槽位时不得延长旧会话时间戳。
		clock = t0.Add(10 * time.Minute)
		wsCtx := KongWithSessionCountHash(ctx, "sess-live")
		_, _, err := svc.SelectAccountWithScheduler(wsCtx, &groupID, "", "sess-live", "gpt-5.4", nil, OpenAIUpstreamTransportResponsesWebsocketV2, false)
		if err == nil {
			t.Fatalf("WS 探测应失败")
		}
		drainKongLivenessFinals(l)
		if got := cache.sessions[39131]["sess-live"]; !got.Equal(t0) {
			t.Fatalf("被拒的 WS 候选释放并发槽时不得刷新已有会话时间戳：got %v want %v", got, t0)
		}

		// 随后同会话以 HTTP 真正命中粘性账号 39131，释放时应由续期器正常做结束刷新。
		sel, _, err := svc.SelectAccountWithScheduler(wsCtx, &groupID, "", "sess-live", "gpt-5.4", nil, OpenAIUpstreamTransportHTTPSSE, false)
		if err != nil || sel == nil || sel.Account.ID != 39131 {
			t.Fatalf("HTTP 回退应命中粘性账号 39131：sel=%+v err=%v", sel, err)
		}
		clock = t0.Add(12 * time.Minute)
		sel.ReleaseFunc()
		drainKongLivenessFinals(l)
		if got := cache.sessions[39131]["sess-live"]; !got.Equal(clock) {
			t.Fatalf("被接受的 HTTP 候选释放时应正常刷新会话：got %v want %v", got, clock)
		}
	})
}
