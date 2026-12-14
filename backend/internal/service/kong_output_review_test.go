package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const (
	kongReviewCreated   = `{"type":"response.created","response":{"id":"resp_1"}}`
	kongReviewKeepalive = `{"type":"keepalive","sequence_number":2}`
	kongReviewItem      = `{"type":"response.output_item.added","item":{"type":"reasoning","id":"rs_1"}}`
	kongReviewArgs      = `{"type":"response.function_call_arguments.delta","delta":"{}"}`
	kongReviewClean     = `{"type":"response.metadata","metadata":{"openai_chatgpt_moderation_metadata":{"prompt":{"omnimod":{"outputs":[{"is_blocked":false,"results":[{"category_flags":{"violence":false}}]}]}},"generation":{},"tool_call":{}}}}`
	kongReviewFlagged   = `{"type":"response.metadata","metadata":{"openai_chatgpt_moderation_metadata":{"generation":{"omnimod":{"outputs":[{"is_blocked":false,"results":[{"category_flags":{"violence":false}}]}]}},"tool_call":{"cyber_security":{"outputs":[{"is_blocked":true,"results":[{"category_flags":{"cyber/misuse":true,"free text with spaces":true}}]}]}}}}}`
	kongReviewCompleted = `{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"message"}],"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`
)

// kongReviewTestStream 按给定的间隔吐事件，用来分开“第一个输出”与“结束”的时刻。
type kongReviewTestStream struct {
	steps []kongReviewTestStep
	buf   bytes.Buffer
	end   error
}

type kongReviewTestStep struct {
	wait time.Duration
	data string
}

func (s *kongReviewTestStream) Read(p []byte) (int, error) {
	for s.buf.Len() == 0 {
		if len(s.steps) == 0 {
			if s.end != nil {
				return 0, s.end
			}
			return 0, io.EOF
		}
		step := s.steps[0]
		s.steps = s.steps[1:]
		time.Sleep(step.wait)
		_, _ = s.buf.WriteString("data: " + step.data + "\n\n")
	}
	return s.buf.Read(p)
}

func (s *kongReviewTestStream) Close() error { return nil }

func kongReviewForward(t *testing.T, body io.ReadCloser) (*gin.Context, *httptest.ResponseRecorder, *OpenAIForwardResult, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.177.3")
	c.Request.Header.Set("session_id", "sess-review")
	upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: body}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := &Account{ID: 7, Name: "acc", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1, Status: StatusActive, Schedulable: true,
		Credentials: map[string]any{"access_token": "t", "chatgpt_account_id": "a"}, Extra: map[string]any{"openai_passthrough": true}}
	result, err := svc.Forward(context.Background(), c, account,
		[]byte(`{"model":"gpt-6.3-astra","stream":true,"reasoning":{"effort":"disabled"},"instructions":"x","input":[{"type":"message","role":"user","content":"hi"}]}`))
	return c, rec, result, err
}

func TestKongOutputReview_UsageRow(t *testing.T) {
	before := time.Now().UnixMilli()
	// 受审的样子：开头的事件早到，全部输出最后一起放。
	_, rec, result, err := kongReviewForward(t, &kongReviewTestStream{steps: []kongReviewTestStep{
		{0, kongReviewCreated}, {0, kongReviewKeepalive}, {120 * time.Millisecond, kongReviewItem}, {0, kongReviewArgs}, {0, kongReviewFlagged}, {0, kongReviewCompleted},
	}})
	require.NoError(t, err)
	review := result.KongRequestFeatures.Review
	require.NotNil(t, review)
	require.GreaterOrEqual(t, review.At, before)
	require.GreaterOrEqual(t, *review.FirstOutput, 100, "开头的 created 与心跳不算输出")
	require.Less(t, *review.End-*review.FirstOutput, 80, "输出憋到最后才放")
	require.Empty(t, review.Fin)
	require.Equal(t, &KongModeration{N: 1, Gen: true, Hit: []KongModerationHit{{Layer: "tool_call/cyber_security", Blocked: true, Categories: []string{"cyber/misuse", "?"}}}}, review.Mod)
	require.Contains(t, rec.Body.String(), "free text with spaces", "转发给客户端的内容不变")

	// 正常的样子：第一个输出早到。
	c, _, result, err := kongReviewForward(t, &kongReviewTestStream{steps: []kongReviewTestStep{
		{0, kongReviewCreated}, {0, kongReviewItem}, {120 * time.Millisecond, kongReviewArgs}, {0, kongReviewClean}, {0, kongReviewCompleted},
	}})
	require.NoError(t, err)
	review = result.KongRequestFeatures.Review
	require.GreaterOrEqual(t, *review.End-*review.FirstOutput, 100)
	require.Equal(t, &KongModeration{N: 1}, review.Mod, "审过而没有命中")
	require.Empty(t, KongFailedStreams(c))

	raw, err := json.Marshal(result.KongRequestFeatures)
	require.NoError(t, err)
	require.Less(t, len(raw), 110, string(raw))
}

func TestKongOutputReview_FailedAttempts(t *testing.T) {
	blocked := func(message string) string {
		raw, _ := json.Marshal(map[string]any{"type": "response.failed", "response": map[string]any{
			"id": "resp_1", "status": "failed", "instructions": strings.Repeat("x", 40<<10), "error": map[string]any{"code": "invalid_request_error", "message": message},
		}})
		return string(raw)
	}
	c, _, result, err := kongReviewForward(t, &kongReviewTestStream{steps: []kongReviewTestStep{{0, kongReviewCreated}, {0, kongReviewFlagged}, {0, blocked("Request blocked.")}}})
	require.Error(t, err)
	require.Nil(t, result)
	failed := KongFailedStreams(c)
	require.Len(t, failed, 1)
	require.Nil(t, failed[0].Own)
	require.Equal(t, "Request blocked.", failed[0].Event.Message)
	require.Equal(t, int64(7), failed[0].Event.AccountID)
	require.Equal(t, KongStreamAttemptKind, failed[0].Event.Kind)
	kong := failed[0].Event.Kong
	require.Equal(t, "sess-review", kong.SessionID)
	require.Equal(t, "persistent", kong.Effort)
	require.Equal(t, "gpt-6.3-astra", kong.Model)
	require.Equal(t, "invalid_request_error", kong.Code)
	require.Positive(t, kong.BodyBytes)
	require.Equal(t, "failed", kong.Review.Fin)
	require.Nil(t, kong.Review.FirstOutput, "没有输出就不写")
	require.NotNil(t, kong.Review.End)
	require.True(t, kong.Review.Mod.Hit[0].Blocked)

	// 提示里引用了请求内容：只记长度。
	c, _, _, err = kongReviewForward(t, &kongReviewTestStream{steps: []kongReviewTestStep{{0, kongReviewCreated}, {0, blocked("bad input: secret prompt")}}})
	require.Error(t, err)
	failed = KongFailedStreams(c)
	require.Len(t, failed, 1)
	require.NotContains(t, failed[0].Event.Message, "secret")
	require.Equal(t, len("bad input: secret prompt"), failed[0].Event.Kong.MessageLen)

	// 出字之前就断流：换号用的错误事件已经有一条，并到那一条上，不另加。
	c, _, _, err = kongReviewForward(t, &kongReviewTestStream{steps: []kongReviewTestStep{{0, kongReviewCreated}}, end: io.ErrUnexpectedEOF})
	require.Error(t, err)
	v, _ := c.Get(OpsUpstreamErrorsKey)
	events, _ := v.([]*OpsUpstreamErrorEvent)
	require.Len(t, events, 1)
	merged := KongMergeFailedStreams(events, KongFailedStreams(c))
	require.Len(t, merged, 1)
	require.Equal(t, events[0].Kind, merged[0].Kind)
	require.Equal(t, "cut", merged[0].Kong.Review.Fin)
	require.Nil(t, events[0].Kong, "不改动传入的事件")
}

// 归属只看清单里的位置，不看时刻：同一毫秒里前一次的事件与后一次的发出分得开。
func TestKongFailedStreams_Ownership(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	one, two := &Account{ID: 1}, &Account{ID: 2}
	failStream := func(account *Account, during ...string) {
		r := kongStartOutputReview(c)
		for _, kind := range during {
			appendOpsUpstreamError(c, OpsUpstreamErrorEvent{AccountID: account.ID, Kind: kind, Message: kind})
		}
		r.code = kindOr(during)
		r.fail(c, account, "gpt-6.3-astra", nil, 1)
	}
	// 账号 1：HTTP 拒绝一次（没有流）→ 重发，流内被拒、没有登记事件。
	kongStartOutputReview(c)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{AccountID: 1, Kind: "http-retry", Message: "x"})
	failStream(one)
	// 账号 1：流失败，compact 回退在流处理返回之后才登记 retry；再重发，换号时登记 failover，且这条按规则不记。
	failStream(one)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{AccountID: 1, Kind: "compact-retry", Message: "x"})
	failStream(one, "failover")
	kongOpsUpstreamErrors(c)[2].SkipMonitoring = true
	failStream(two, "after-output")

	failed := KongFailedStreams(c)
	require.Len(t, failed, 4)
	require.Nil(t, failed[0].Own, "前面的 HTTP 拒绝不是它的")
	require.Equal(t, "compact-retry", failed[1].Own.Kind)
	require.Equal(t, "failover", failed[2].Own.Kind)
	require.Equal(t, "after-output", failed[3].Own.Kind)

	kinds := func(events []*OpsUpstreamErrorEvent) (out []string) {
		for _, ev := range events {
			mark := ""
			if ev.Kong != nil {
				mark = "+"
			}
			out = append(out, ev.Kind+mark)
		}
		return out
	}
	all := kongOpsUpstreamErrors(c)
	require.Equal(t, []string{"http-retry", "compact-retry+", "failover+", "after-output+", "stream_attempt+"}, kinds(KongMergeFailedStreams(all, failed)))
	visible := []*OpsUpstreamErrorEvent{all[0], all[1], all[3]}
	require.Equal(t, []string{"http-retry", "compact-retry+", "after-output+", "stream_attempt+"}, kinds(KongMergeFailedStreams(visible, failed)), "按规则滤掉的不补回来")
	require.Equal(t, []string{"stream_attempt+", "compact-retry+", "after-output+"}, kinds(KongMergeFailedStreams(nil, failed)), "cyber 的日志没有清单，带上原来的事件")
	for _, ev := range all {
		require.Nil(t, ev.Kong, "不改动传入的事件")
	}
}

func kindOr(kinds []string) string {
	if len(kinds) > 0 {
		return kinds[0]
	}
	return "none"
}

func TestKongMergeModeration_Bounds(t *testing.T) {
	var m *KongModeration
	require.Nil(t, kongMergeModeration(m, []byte(`{"type":"response.metadata","metadata":{"other":1}}`)), "没有审核结果的元数据不算")
	event := func(layer string, blocked bool, categories int) []byte {
		flags := map[string]bool{}
		for i := range categories {
			flags[layer+"-"+string(rune('a'+i))] = true
		}
		raw, _ := json.Marshal(map[string]any{"metadata": map[string]any{"openai_chatgpt_moderation_metadata": map[string]any{"prompt": map[string]any{
			layer: map[string]any{"outputs": []any{map[string]any{"is_blocked": blocked, "results": []any{map[string]any{"category_flags": flags}}}}}}}}})
		return raw
	}
	for i := range kongReviewMaxLayers {
		m = kongMergeModeration(m, event("l"+string(rune('0'+i)), false, 1))
	}
	require.False(t, m.More)
	m = kongMergeModeration(m, event("late", true, kongReviewMaxCategories+3))
	require.True(t, m.More)
	require.Len(t, m.Hit, kongReviewMaxLayers)
	require.Equal(t, "prompt/late", m.Hit[0].Layer, "有拦截的层挤掉没有拦截的")
	require.Len(t, m.Hit[0].Categories, kongReviewMaxCategories)

	// 同一分类重复很多次不占名额。
	many := `{"category_flags":{"same":true}},`
	raw := `{"metadata":{"openai_chatgpt_moderation_metadata":{"prompt":{"l":{"outputs":[{"results":[` + strings.Repeat(many, 60) + `{"category_flags":{"new":true}}]}]}}}}}`
	require.Equal(t, []KongModerationHit{{Layer: "prompt/l", Categories: []string{"same", "new"}}}, kongMergeModeration(nil, []byte(raw)).Hit)
	require.Equal(t, kongReviewMaxLayers+1, m.N)

	var none *kongReviewRecorder
	none.observe([]byte(kongReviewCompleted), "response.completed")
	require.Nil(t, none.snapshot())
	require.Equal(t, "?", kongReviewName(strings.Repeat("a", 65)))
}
