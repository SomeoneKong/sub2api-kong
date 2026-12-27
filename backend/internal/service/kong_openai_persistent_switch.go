package service

import (
	"bytes"
	"context"
	"strings"

	"github.com/tidwall/gjson"
)

// 账号级的"接不接 persistent"开关。
//
// GPT-6.3 的 persistent（持久推理）会话容易让账号被上游开输出审核，所以要能指定哪些账号不接。开关存在账号 extra 的
// kong_persistent_enabled：只有明确写成 false 才不接，没设的照常接。handler 在选号之前给 persistent 请求的 context 打上
// 标记，两处选号资格检查（旧版选号与高级调度器，含会话粘性、previous_response_id 与抢槽前后的账号复核）据此跳过不接的
// 账号。候选过滤读的是调度快照的投影，开关键要在 filterSchedulerExtra 的清单里。
//
// 开关对之后的选号生效：已经选好账号的请求（包括正在等槽位的）照常做完。

const (
	// KongPersistentEnabledExtraKey 是账号 extra 里的开关键。
	KongPersistentEnabledExtraKey = "kong_persistent_enabled"
	// kongPersistentDisabledReason 是选号过滤统计里的原因名。
	kongPersistentDisabledReason = "persistent_disabled"
	// KongPersistentDisabledMessage 是全部候选账号都不接时给客户端的说明。
	KongPersistentDisabledMessage = "Persistent reasoning is not enabled on any account available to this API key. Choose another reasoning effort, or ask the administrator to enable persistent on an account."
	// kongPersistentWireEffort 是 persistent 在请求里的档位写法。
	kongPersistentWireEffort = "disabled"
)

type kongPersistentRequestKey struct{}

// KongWithPersistentRequest 按请求体记下这次请求是不是 persistent。换号重放时请求体可能已经换了档位，对同一个 ctx 可以
// 重复调用，以最后一次为准。
func KongWithPersistentRequest(ctx context.Context, body []byte) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	persistent := kongIsPersistentRequest(body)
	if persistent == KongIsPersistentContext(ctx) {
		return ctx
	}
	return context.WithValue(ctx, kongPersistentRequestKey{}, persistent)
}

// kongIsPersistentRequest 判断请求是不是 persistent。只看档位、不看模型名：别的模型没有 disabled 这一档，而客户端写的
// 模型名可能经渠道或账号的映射才变成 GPT-6.3。档位取当前实际生效的值（input 里最后一条可识别的 configuration_update
// 优先，忽略末尾未知更新，也认 Chat Completions 的 reasoning_effort 与 Messages 的 output_config.effort）；公开
// Responses API 用独立的 reasoning.experimental.persistent，也算。
func kongIsPersistentRequest(body []byte) bool {
	if !kongMayContainPersistentToken(body) {
		return false
	}
	if _, latest := latestResponsesInputEffort(body, kongRecognizedPersistentEffort); latest != "" {
		return strings.EqualFold(latest, kongPersistentWireEffort)
	}
	effort, hasExperimentalPersistent := kongTopLevelPersistentSignals(body)
	if hasExperimentalPersistent {
		return true
	}
	return strings.EqualFold(effort, kongPersistentWireEffort)
}

// kongMayContainPersistentToken 是保守预判：只在能证明报文绝不可能解码出 disabled（与 strings.EqualFold 同口径，
// 含 Unicode 折叠到 's' 的长 s U+017F）或 persistent 时返回 false，覆盖合法的 Unicode 转义。
func kongMayContainPersistentToken(body []byte) bool {
	if kongContainsASCIIFold(body, kongPersistentWireEffort) ||
		kongContainsASCIIFold(body, "persistent") ||
		bytes.Contains(body, []byte("\u017f")) {
		return true
	}
	for i := 0; ; {
		j := bytes.IndexByte(body[i:], '\\')
		if j < 0 {
			return false
		}
		k := i + j
		if k+5 < len(body) && body[k+1] == 'u' {
			if body[k+2] == '0' && body[k+3] == '0' {
				switch body[k+4] {
				case '4', '5', '6', '7':
					return true
				}
			} else if body[k+2] == '0' && body[k+3] == '1' && body[k+4] == '7' && (body[k+5] == 'f' || body[k+5] == 'F') {
				return true
			}
		}
		i = k + 1
	}
}

func kongContainsASCIIFold(body []byte, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 || len(body) < n {
		return false
	}
	firstLower := lowerNeedle[0]
	firstUpper := firstLower - ('a' - 'A')
	limit := len(body) - n
	for i := 0; i <= limit; i++ {
		if body[i] != firstLower && body[i] != firstUpper {
			continue
		}
		matched := true
		for j := 1; j < n; j++ {
			c := body[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != lowerNeedle[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func kongRecognizedPersistentEffort(effort string) bool {
	return normalizeReasoningEffortMappingSource(effort) != "" || strings.EqualFold(effort, kongPersistentWireEffort)
}

func kongTopLevelPersistentSignals(body []byte) (string, bool) {
	root := parseRawJSONView(body)
	if !root.IsObject() {
		return "", false
	}
	var (
		reasoningEffort           string
		reasoningEffortTop        string
		outputConfigEffort        string
		hasExperimentalPersistent bool
		seenReasoning             bool
		seenReasoningTop          bool
		seenOutputConfig          bool
	)
	root.ForEach(func(key, value gjson.Result) bool {
		switch key.String() {
		case "reasoning":
			if !hasExperimentalPersistent && value.Get("experimental.persistent").IsObject() {
				hasExperimentalPersistent = true
				return false
			}
			if !seenReasoning {
				if effort := value.Get("effort"); effort.Exists() {
					seenReasoning = true
					reasoningEffort = strings.TrimSpace(effort.String())
				}
			}
		case "reasoning_effort":
			if !seenReasoningTop {
				seenReasoningTop = true
				reasoningEffortTop = strings.TrimSpace(value.String())
			}
		case "output_config":
			if !seenOutputConfig {
				if effort := value.Get("effort"); effort.Exists() {
					seenOutputConfig = true
					outputConfigEffort = strings.TrimSpace(effort.String())
				}
			}
		}
		return true
	})
	if hasExperimentalPersistent {
		return "", true
	}
	if reasoningEffort != "" {
		return reasoningEffort, false
	}
	if reasoningEffortTop != "" {
		return reasoningEffortTop, false
	}
	return outputConfigEffort, false
}

// KongIsPersistentContext 报告 ctx 是否带着 persistent 请求的标记。
func KongIsPersistentContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	marked, _ := ctx.Value(kongPersistentRequestKey{}).(bool)
	return marked
}

// KongAcceptsPersistent 报告账号接不接 persistent 请求。
func (a *Account) KongAcceptsPersistent() bool {
	if a == nil || a.Extra == nil {
		return true
	}
	enabled, ok := a.Extra[KongPersistentEnabledExtraKey].(bool)
	return !ok || enabled
}

// kongPersistentVetoed 报告这次请求是 persistent、而账号不接。
func kongPersistentVetoed(ctx context.Context, account *Account) bool {
	return KongIsPersistentContext(ctx) && !account.KongAcceptsPersistent()
}

// KongWSPersistentTurnAllowed 报告 WebSocket 连接上的这一轮能不能继续用连接绑定的账号：连接中途可以换档，账号却换不了。
// 开关按账号当前的设置判断，读不到时按建连时的对象。
func (s *OpenAIGatewayService) KongWSPersistentTurnAllowed(ctx context.Context, account *Account, payload []byte) bool {
	if s == nil || account == nil || !kongIsPersistentRequest(payload) {
		return true
	}
	if current, err := s.kongPlanAccount(ctx, account.ID); err == nil {
		account = current
	}
	return account.KongAcceptsPersistent()
}

// KongPersistentUnavailable 报告这次 persistent 请求选不到号是不是因为候选账号全都不接。候选含暂时不可用的账号：
// 有接的账号、只是此刻忙或限流时返回 false，按平常的容量不足处理，让客户端重试。
func (s *OpenAIGatewayService) KongPersistentUnavailable(ctx context.Context, groupID *int64, requestedModel string, requiredCapability OpenAIEndpointCapability, platform string) bool {
	if s == nil || s.accountRepo == nil || !KongIsPersistentContext(ctx) {
		return false
	}
	requestedModel = strings.TrimSpace(requestedModel)
	var platforms []string
	if openAICompositePoolActive(ctx) {
		platforms = activeCompositePoolPlatformsForDiagnosis(ctx)
		if len(platforms) == 0 {
			return false
		}
	} else {
		platforms = []string{NormalizeOpenAICompatiblePlatform(platform)}
	}
	origGroupID := groupID
	queryGroupID := groupID
	includeGrouped := false
	if s.cfg.UsesSharedSimpleModePool() {
		queryGroupID, includeGrouped = nil, true
	}
	accounts, err := s.accountRepo.ListModelAvailabilityCandidates(ctx, queryGroupID, platforms, includeGrouped)
	if err != nil {
		return false
	}
	if requiredCapability == OpenAIEndpointCapabilityCodexVideoRead {
		ctx = s.withOpenAIVideoSchedulingChannelContext(ctx, origGroupID)
	}
	vetoed := false
	for i := range accounts {
		account := &accounts[i]
		if source, ok := CompositeRouteSourceFromContext(ctx); ok && source == CompositeRouteSourceAccount {
			if publicModel, modelOK := RequestedPublicModelFromContext(ctx); modelOK && !CompositeAccountMeetsClaimTier(ctx, account, publicModel) {
				continue
			}
		}
		if !openAISchedulingModelSupported(ctx, account, requestedModel, false) || !account.SupportsOpenAIEndpointCapability(requiredCapability) {
			continue
		}
		if requiredCapability == OpenAIEndpointCapabilityCodexVideoRead {
			if openAIVideoReadAccountBridgeVetoReason(ctx, s, origGroupID, account) != "" ||
				isOpenAIVideoReadModelUnsupportedForAccount(ctx, s.channelService, origGroupID, account, requestedModel) {
				continue
			}
		}
		if account.KongAcceptsPersistent() {
			return false
		}
		vetoed = true
	}
	return vetoed
}
