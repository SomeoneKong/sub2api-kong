package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	kongPersistentTestModel = "gpt-6.3-astra"
	kongPersistentTestBody  = `{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"},"input":[]}`
)

func TestKongIsPersistentRequest(t *testing.T) {
	update := func(top, last string) string {
		return `{"model":"gpt-6.3-astra","reasoning":{"effort":"` + top + `"},"input":[{"type":"configuration_update","reasoning":{"effort":"high"}},{"type":"configuration_update","reasoning":{"effort":"` + last + `"}}]}`
	}
	for name, tc := range map[string]struct {
		body string
		want bool
	}{
		"persistent":                   {kongPersistentTestBody, true},
		"max":                          {`{"model":"gpt-6.3-astra","reasoning":{"effort":"max"}}`, false},
		"no effort":                    {`{"model":"gpt-6.3-astra"}`, false},
		"switched to persistent":       {update("max", "disabled"), true},
		"switched away":                {update("disabled", "max"), false},
		"public API shape":             {`{"model":"gpt-6.3-astra","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`, true},
		"chat completions":             {`{"model":"gpt-6.3-astra","reasoning_effort":"disabled"}`, true},
		"messages":                     {`{"model":"gpt-6.3-astra","output_config":{"effort":"disabled"}}`, true},
		"thinking disabled":            {`{"model":"gpt-6.3-astra","thinking":{"type":"disabled"},"output_config":{"effort":"high"}}`, false},
		"aliased model":                {`{"model":"my-alias","reasoning":{"effort":"disabled"}}`, true},
		"words in the text":            {`{"model":"gpt-6.3-astra","reasoning":{"effort":"max"},"input":"persistent is disabled"}`, false},
		"escaped disabled effort":      {`{"model":"gpt-6.3-astra","reasoning":{"effort":"dis\u0061bled"},"input":[]}`, true},
		"uppercase disabled effort":    {`{"model":"gpt-6.3-astra","reasoning":{"effort":"DISABLED"},"input":[]}`, true},
		"long-s literal effort":        {`{"model":"gpt-6.3-astra","reasoning":{"effort":"diſabled"},"input":[]}`, true},
		"long-s escaped effort":        {`{"model":"gpt-6.3-astra","reasoning":{"effort":"di\u017Fabled"},"input":[]}`, true},
		"long-s escaped update":        {`{"model":"gpt-6.3-astra","input":[{"type":"configuration_update","reasoning":{"effort":"di\u017fabled"}}]}`, true},
		"long-s in plain text":         {`{"model":"gpt-6.3-astra","reasoning":{"effort":"max"},"input":"diſabled text"}`, false},
		"escaped persistent object":    {`{"model":"gpt-6.3-astra","reasoning":{"experimental":{"pers\u0069stent":{"deadline":"24h"}}}}`, true},
		"disabled then unknown update": {`{"model":"gpt-6.3-astra","input":[{"type":"configuration_update","reasoning":{"effort":"disabled"}},{"type":"configuration_update","reasoning":{"effort":"unknown"}}]}`, true},
		"disabled high then unknown":   {`{"model":"gpt-6.3-astra","input":[{"type":"configuration_update","reasoning":{"effort":"disabled"}},{"type":"configuration_update","reasoning":{"effort":"high"}},{"type":"configuration_update","reasoning":{"effort":"unknown"}}]}`, false},
		"top disabled plus unknown":    {`{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"},"input":[{"type":"configuration_update","reasoning":{"effort":"unknown"}}]}`, true},
		"non-effort update ignored":    {`{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"},"input":[{"type":"configuration_update","text":{"verbosity":"low"}}]}`, true},
		"persistent obj overridden by high update": {
			`{"model":"gpt-6.3-astra","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},"input":[{"type":"configuration_update","reasoning":{"effort":"high"}}]}`,
			false,
		},
		"persistent obj kept by disabled update": {
			`{"model":"gpt-6.3-astra","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},"input":[{"type":"configuration_update","reasoning":{"effort":"disabled"}}]}`,
			true,
		},
		"persistent obj high then unknown update": {
			`{"model":"gpt-6.3-astra","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},"input":[{"type":"configuration_update","reasoning":{"effort":"high"}},{"type":"configuration_update","reasoning":{"effort":"unknown"}}]}`,
			false,
		},
		"persistent obj plus top high without update": {
			`{"model":"gpt-6.3-astra","reasoning":{"effort":"high","experimental":{"persistent":{"deadline":"24h"}}},"input":[]}`,
			true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, kongIsPersistentRequest([]byte(tc.body)))
		})
	}
}

func TestKongWithPersistentRequest_LastCallWins(t *testing.T) {
	normal := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"max"}}`)
	ctx := KongWithPersistentRequest(context.Background(), normal)
	require.False(t, KongIsPersistentContext(ctx))
	ctx = KongWithPersistentRequest(ctx, []byte(kongPersistentTestBody))
	require.True(t, KongIsPersistentContext(ctx))
	require.False(t, KongIsPersistentContext(KongWithPersistentRequest(ctx, normal)), "重放换回普通档位时要清掉标记")
}

func TestAccountKongAcceptsPersistent(t *testing.T) {
	require.True(t, (&Account{}).KongAcceptsPersistent(), "没设置的照常接")
	require.True(t, (&Account{Extra: map[string]any{KongPersistentEnabledExtraKey: true}}).KongAcceptsPersistent())
	require.True(t, (&Account{Extra: map[string]any{KongPersistentEnabledExtraKey: nil}}).KongAcceptsPersistent())
	require.False(t, (&Account{Extra: map[string]any{KongPersistentEnabledExtraKey: false}}).KongAcceptsPersistent())
}

func kongPersistentTestAccounts(groupID int64, accepts ...any) []Account {
	accounts := make([]Account, 0, len(accepts))
	for i, v := range accepts {
		a := newOpenAIImageSizeTestAccount(82001+int64(i), i)
		a.GroupIDs = []int64{groupID}
		if v != nil {
			a.Extra = map[string]any{KongPersistentEnabledExtraKey: v}
		}
		accounts = append(accounts, a)
	}
	return accounts
}

func TestKongPersistentSwitch_Selection(t *testing.T) {
	persistent := KongWithPersistentRequest(context.Background(), []byte(kongPersistentTestBody))
	for _, mode := range openAIImageSizeSchedulerModes {
		t.Run(mode.name, func(t *testing.T) {
			groupID := int64(94001)
			cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:session-a": 82001}}
			svc := newOpenAIImageSizeSchedulerTestService(mode, kongPersistentTestAccounts(groupID, false, nil), cache, schedulerTestConcurrencyCache{})
			require.NoError(t, svc.getOpenAIWSStateStore().BindResponseAccount(context.Background(), groupID, "resp_persistent", 82001, time.Hour))
			pick := func(ctx context.Context, previousResponseID, session string) int64 {
				selection, _, err := svc.SelectAccountWithScheduler(ctx, &groupID, previousResponseID, session, kongPersistentTestModel, nil, OpenAIUpstreamTransportAny, false)
				require.NoError(t, err)
				if selection.ReleaseFunc != nil {
					selection.ReleaseFunc()
				}
				return selection.Account.ID
			}
			require.Equal(t, int64(82001), pick(context.Background(), "", "session-a"), "普通请求照常留在粘住的账号上")
			require.Equal(t, int64(82001), pick(context.Background(), "resp_persistent", ""), "普通请求照常续接")

			// 高级调度器在候选里带随机，多选几次：一次都不能落到不接的账号。
			for range 50 {
				require.Equal(t, int64(82002), pick(persistent, "", ""), "新会话")
			}
			require.Equal(t, int64(82002), pick(persistent, "resp_persistent", ""), "续接的响应在不接的账号上要换号")
			require.Equal(t, int64(82002), pick(persistent, "", "session-a"), "会话粘在不接的账号上要换号")
		})
	}
}

func TestKongPersistentSwitch_NoAccountAccepts(t *testing.T) {
	persistent := KongWithPersistentRequest(context.Background(), []byte(kongPersistentTestBody))
	groupID := int64(94002)
	for _, mode := range openAIImageSizeSchedulerModes {
		t.Run(mode.name, func(t *testing.T) {
			svc := newOpenAIImageSizeSchedulerTestService(mode, kongPersistentTestAccounts(groupID, false, false), nil, schedulerTestConcurrencyCache{})
			_, _, err := svc.SelectAccountWithScheduler(persistent, &groupID, "", "", kongPersistentTestModel, nil, OpenAIUpstreamTransportAny, false)
			require.ErrorIs(t, err, ErrNoAvailableAccounts)
			require.True(t, svc.KongPersistentUnavailable(persistent, &groupID, kongPersistentTestModel, OpenAIEndpointCapabilityChatCompletions, PlatformOpenAI))
			require.False(t, svc.KongPersistentUnavailable(context.Background(), &groupID, kongPersistentTestModel, OpenAIEndpointCapabilityChatCompletions, PlatformOpenAI), "普通请求不走这个说明")
			// 显式路由到非 OpenAI 平台（如 Composite 路由到 Grok）且目标平台为空时，不得误用 OpenAI 禁用账号返回 persistent 400。
			require.False(t, svc.KongPersistentUnavailable(persistent, &groupID, kongPersistentTestModel, OpenAIEndpointCapabilityChatCompletions, PlatformGrok), "非 OpenAI 目标平台不应误用 OpenAI 账号判 persistent 不可用")

			svc = newOpenAIImageSizeSchedulerTestService(mode, kongPersistentTestAccounts(groupID, false, nil), nil, schedulerTestConcurrencyCache{})
			require.False(t, svc.KongPersistentUnavailable(persistent, &groupID, kongPersistentTestModel, OpenAIEndpointCapabilityChatCompletions, PlatformOpenAI), "有接的账号、只是此刻选不到时按容量不足处理")

			// 只能做 embeddings 的账号接不了这次请求，不能掩盖"全都不接"。
			accounts := kongPersistentTestAccounts(groupID, false, nil)
			accounts[1].Credentials = map[string]any{"openai_capabilities": []any{"embeddings"}}
			svc = newOpenAIImageSizeSchedulerTestService(mode, accounts, nil, schedulerTestConcurrencyCache{})
			require.True(t, svc.KongPersistentUnavailable(persistent, &groupID, kongPersistentTestModel, OpenAIEndpointCapabilityChatCompletions, PlatformOpenAI))

			// video_read：全局/分组未开视频桥时，仅账号 A 显式开视频桥但不接 persistent、账号 B 继承关闭视频桥但接 persistent，
			// 两者交集为空，应判为 persistent 不可用而非容量不足。
			videoAccounts := kongPersistentTestAccounts(groupID, false, nil)
			videoAccounts[0].Credentials = map[string]any{"chatgpt_account_id": "acct-a"}
			videoAccounts[0].Extra[CodexVideoReadBridgeExtraKey] = true
			videoAccounts[1].Credentials = map[string]any{"chatgpt_account_id": "acct-b"}
			svc = newOpenAIImageSizeSchedulerTestService(mode, videoAccounts, nil, schedulerTestConcurrencyCache{})
			require.True(t, svc.KongPersistentUnavailable(persistent, &groupID, kongPersistentTestModel, OpenAIEndpointCapabilityCodexVideoRead, PlatformOpenAI))

			// 账号 B 也显式开启视频桥时，存在同时支持 video_read 与 persistent 的候选，此时按容量不足处理。
			videoAccounts[1].Extra = map[string]any{CodexVideoReadBridgeExtraKey: true}
			svc = newOpenAIImageSizeSchedulerTestService(mode, videoAccounts, nil, schedulerTestConcurrencyCache{})
			require.False(t, svc.KongPersistentUnavailable(persistent, &groupID, kongPersistentTestModel, OpenAIEndpointCapabilityCodexVideoRead, PlatformOpenAI))
		})
	}
}

func TestKongWSPersistentTurnAllowed(t *testing.T) {
	ctx := context.Background()
	normal := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"max"}}`)
	off := kongPersistentTestAccounts(94003, false)
	on := kongPersistentTestAccounts(94003, nil)

	svc := &OpenAIGatewayService{accountRepo: schedulerTestOpenAIAccountRepo{accounts: off}}
	require.False(t, svc.KongWSPersistentTurnAllowed(ctx, &on[0], []byte(kongPersistentTestBody)), "建连之后才关掉的，也按当前设置判断")
	require.True(t, svc.KongWSPersistentTurnAllowed(ctx, &on[0], normal))

	svc = &OpenAIGatewayService{accountRepo: schedulerTestOpenAIAccountRepo{accounts: on}}
	require.True(t, svc.KongWSPersistentTurnAllowed(ctx, &off[0], []byte(kongPersistentTestBody)), "重新打开的立即可用")

	svc = &OpenAIGatewayService{}
	require.False(t, svc.KongWSPersistentTurnAllowed(ctx, &off[0], []byte(kongPersistentTestBody)), "读不到账号时按建连时的对象")
}
