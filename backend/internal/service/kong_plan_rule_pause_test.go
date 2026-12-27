//go:build unit

package service

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 计划规则暂停的账号只作兜底：契约、粘性会话换号、长连接逐轮复核。

func TestKongPlanContract_PausedBy(t *testing.T) {
	parse := func(entry string) error {
		_, err := ParseKongPlanDispatch(strings.NewReader(`{"generation": 1, "seq": 1, "plan_version": 1, "cycle_id": "c", "fallback": [],
			"snapshot": {"expires_at": "2099-01-01T00:00:00Z", "accounts": [` + entry + `]}}`))
		return err
	}
	require.NoError(t, parse(`{"id": 3, "tier": "normal", "paused": true, "paused_by": "rule"}`))
	require.ErrorContains(t, parse(`{"id": 3, "tier": "normal", "paused_by": "rule"}`), "paused_by")
	require.ErrorContains(t, parse(`{"id": 3, "tier": "normal", "paused": false, "paused_by": "rule"}`), "paused_by")
	require.ErrorContains(t, parse(`{"id": 3, "tier": "normal", "paused": true, "paused_by": "heat"}`), "paused_by")

	for _, fb := range []string{`{"id": 3, "tier": "normal", "paused_by": "rule"}`, `{"id": 3, "tier": "normal", "paused": true, "paused_by": "rule"}`} {
		_, err := ParseKongPlanDispatch(strings.NewReader(`{"generation": 1, "seq": 1, "plan_version": 1, "cycle_id": "c",
			"fallback": [` + fb + `], "snapshot": {"expires_at": "2099-01-01T00:00:00Z", "accounts": []}}`))
		require.ErrorContains(t, err, "fallback[0]", "兜底条目不能带暂停：%s", fb)
	}

	// 没给 paused_by 的条目内容指纹不变
	require.Equal(t, kongPlanSHA256(KongPlanEntry{ID: 3, Tier: "normal", Active: true, Paused: true}),
		kongPlanSHA256(struct {
			ID             int64               `json:"id"`
			Tier           string              `json:"tier"`
			Active         bool                `json:"active"`
			Imminent       bool                `json:"imminent"`
			AdmitBelow     *KongPlanAdmitBelow `json:"admit_below"`
			MaxSessions    *int                `json:"max_sessions"`
			MaxConcurrency *int                `json:"max_concurrency"`
			Credits        *KongPlanCredits    `json:"credits"`
			Paused         bool                `json:"paused,omitempty"`
		}{ID: 3, Tier: "normal", Active: true, Paused: true}))
}

// newKongRulePauseHarness：账号 1 被计划规则暂停（或 pausedJSON 给的其他暂停写法），账号 2 正常、会话上限 1；都在第一层。
func newKongRulePauseHarness(t *testing.T, pausedJSON string) (*kongPlanSelHarness, *kongPlanFakeBindings) {
	t.Helper()
	th := newKongPlanTierHarness(t)
	accounts := []Account{th.selAccount(1, 1, 0, 80), th.selAccount(2, 5, 1, 50)}
	entries := fmt.Sprintf(`[{"id": 1, "tier": "normal"%s}, {"id": 2, "tier": "normal"}]`, pausedJSON)
	h := newKongPlanSelHarness(t, accounts, stubConcurrencyCache{}, entries)
	if h.sess.sticky.sessionBindings == nil {
		h.sess.sticky.sessionBindings = map[string]int64{}
	}
	fake := newKongPlanFakeBindings()
	fake.sticky = h.sess.sticky.sessionBindings
	h.rt.bindings = fake
	kongPlanPendingReselects.m = map[string]kongPlanReselect{}
	return h, fake
}

func TestKongPlanRulePause_StickyMovesWhenNormalAccountHasRoom(t *testing.T) {
	h, fake := newKongRulePauseHarness(t, `, "paused": true, "paused_by": "rule"`)
	h.sess.sticky.sessionBindings["openai:s1"] = 1

	sel := h.sess.selectAccount(t, context.Background(), "s1")
	require.Equal(t, int64(2), sel.Account.ID, "有正常账号能接：不复用规则暂停的绑定")
	require.Equal(t, int64(2), h.sess.sticky.sessionBindings["openai:s1"], "第 2 层经条件替换写为新账号")
	require.Equal(t, []string{"1|openai:s1|1->2"}, fake.replaced)
	require.Equal(t, int64(1), sel.kongPlanReselectFrom)

	// 准入后条件替换遇到绑定已变为 2 时不再覆盖
	group := int64(1)
	require.NoError(t, h.sess.svc.BindStickySessionAfterProfitAdmission(KongPlanReselectCtx(context.Background(), sel), &group, "s1", 3))
	require.Equal(t, int64(2), h.sess.sticky.sessionBindings["openai:s1"])
}

func TestKongPlanRulePause_StickyStaysWhenNoNormalAccountHasRoom(t *testing.T) {
	h, _ := newKongRulePauseHarness(t, `, "paused": true, "paused_by": "rule"`)
	h.sess.sticky.sessionBindings = map[string]int64{"openai:s1": 1}
	h.sess.cache.put(2, "other") // 账号 2 的会话已满

	sel := h.sess.selectAccount(t, context.Background(), "s1")
	require.Equal(t, int64(1), sel.Account.ID, "正常账号都接不住：照常复用")
	_, ok := kongPlanPendingReselects.take(1, "openai:s1", h.now)
	require.False(t, ok)
}

func TestKongPlanRulePause_OtherPausesKeepBinding(t *testing.T) {
	h, _ := newKongRulePauseHarness(t, `, "paused": true`)
	h.sess.sticky.sessionBindings = map[string]int64{"openai:s1": 1}

	sel := h.sess.selectAccount(t, context.Background(), "s1")
	require.Equal(t, int64(1), sel.Account.ID, "不是计划规则的暂停：已绑定的会话照常复用")
}

func TestKongPlanRulePause_NewSessionAvoidsRulePausedAccount(t *testing.T) {
	h, _ := newKongRulePauseHarness(t, `, "paused": true, "paused_by": "rule"`)
	sel := h.sess.selectAccount(t, context.Background(), "s-new")
	require.Equal(t, int64(2), sel.Account.ID, "规则暂停的账号在计划暂停段，排在正常账号之后")
}

func TestKongPlanRulePause_WSTurn(t *testing.T) {
	h, _ := newKongRulePauseHarness(t, `, "paused": true, "paused_by": "rule"`)
	svc := h.sess.svc
	ctx := context.Background()
	group := int64(1)
	paused := h.selAccount(1, 1, 0, 80)
	userTurn := []byte(`{"type":"response.create","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}]}`)
	toolTurn := []byte(`{"type":"response.create","input":[{"type":"function_call_output","call_id":"c1","output":"ok"}]}`)

	require.True(t, svc.KongPlanWSRuleTurnAllowed(ctx, &group, &paused, 1, userTurn), "首轮放行")
	require.False(t, svc.KongPlanWSRuleTurnAllowed(ctx, &group, &paused, 2, userTurn), "新一轮、有正常账号能接：请重连")
	require.True(t, svc.KongPlanWSRuleTurnAllowed(ctx, &group, &paused, 2, toolTurn), "接着工具输出的轮次留在原账号")

	normal := h.selAccount(2, 5, 1, 50)
	require.True(t, svc.KongPlanWSRuleTurnAllowed(ctx, &group, &normal, 2, userTurn), "没被规则暂停的账号不动")

	h.sess.cache.put(2, "other")
	require.True(t, svc.KongPlanWSRuleTurnAllowed(ctx, &group, &paused, 2, userTurn), "正常账号都接不住：照常在原账号跑")
}

func TestKongPlanRulePause_PersistentSkipsNonPersistentCandidate(t *testing.T) {
	th := newKongPlanTierHarness(t)
	acc1 := th.selAccount(1, 1, 0, 80)
	acc2 := th.selAccount(2, 5, 1, 50)
	acc2.Extra[KongPersistentEnabledExtraKey] = false
	accounts := []Account{acc1, acc2}
	h := newKongPlanSelHarness(t, accounts, stubConcurrencyCache{}, `[{"id": 1, "tier": "normal", "paused": true, "paused_by": "rule"}, {"id": 2, "tier": "normal"}]`)
	svc := h.sess.svc
	ctx := context.Background()
	group := int64(1)
	persistentTurn := []byte(`{"type":"response.create","model":"gpt-6.3-astra","reasoning":{"effort":"disabled"},"input":[{"type":"message","role":"user","content":"next"}]}`)
	normalTurn := []byte(`{"type":"response.create","model":"gpt-6.3-astra","reasoning":{"effort":"high"},"input":[{"type":"message","role":"user","content":"next"}]}`)

	require.True(t, svc.KongPlanWSRuleTurnAllowed(ctx, &group, &acc1, 2, persistentTurn), "唯一正常账号不接 persistent 时不应误关原连接")
	require.False(t, svc.KongPlanWSRuleTurnAllowed(ctx, &group, &acc1, 2, normalTurn), "普通档位仍由正常账号接替")
	require.False(t, svc.kongPlanHasNormalCandidate(KongWithPersistentRequest(ctx, persistentTurn), h.rt, &group, 1, h.now))
	require.True(t, svc.kongPlanHasNormalCandidate(ctx, h.rt, &group, 1, h.now))
}

// 排队把负载率推到 100%（在途 + 排队 ≥ 负载因子）的账号不算能接，与选号同一口径。
func TestKongPlanRulePause_QueuedAccountIsNotNormalCandidate(t *testing.T) {
	th := newKongPlanTierHarness(t)
	accounts := []Account{th.selAccount(1, 1, 0, 80), th.selAccount(2, 5, 1, 50)}
	conc := stubConcurrencyCache{loadMap: map[int64]*AccountLoadInfo{2: {AccountID: 2, CurrentConcurrency: 1, WaitingCount: 4}}}
	h := newKongPlanSelHarness(t, accounts, conc, `[{"id": 1, "tier": "normal", "paused": true, "paused_by": "rule"}, {"id": 2, "tier": "normal"}]`)
	group := int64(1)
	require.False(t, h.sess.svc.kongPlanHasNormalCandidate(context.Background(), h.rt, &group, 1, h.now))
}

func TestKongPlanWSTurnContinues(t *testing.T) {
	require.True(t, kongPlanWSTurnContinues([]byte(`{"input":[{"type":"message"},{"type":"custom_tool_call_output"}]}`)))
	require.False(t, kongPlanWSTurnContinues([]byte(`{"input":[{"type":"message","role":"user"}]}`)))
	require.False(t, kongPlanWSTurnContinues([]byte(`{"input":"hi"}`)))
	require.False(t, kongPlanWSTurnContinues([]byte(`{}`)))
}

func TestKongPlanRulePause_RoutingViewShowsPausedBy(t *testing.T) {
	h, _ := newKongRulePauseHarness(t, `, "paused": true, "paused_by": "rule"`)
	acc := h.selAccount(1, 1, 0, 80)
	res := h.rt.tier(context.Background(), &acc, h.now)
	v := &KongPlanAccountView{ID: 1}
	require.Equal(t, KongPlanPausedByRule, kongPlanRouting(res, v, &acc, h.now).PausedBy)
	other := h.selAccount(2, 5, 1, 50)
	require.Empty(t, kongPlanRouting(h.rt.tier(context.Background(), &other, h.now), &KongPlanAccountView{ID: 2}, &other, h.now).PausedBy)
}
