package handler

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// kongDispatchPausedRepo 是一份“暂停”的放行额度设置，豁免名单为空。
type kongDispatchPausedRepo struct{ next time.Time }

func (r kongDispatchPausedRepo) GetKongDispatchBudget(context.Context) (*service.KongDispatchBudgetSetting, error) {
	now := time.Now().UTC()
	return &service.KongDispatchBudgetSetting{State: service.KongDispatchStatePause, StartAt: now, NextEvalAt: r.next,
		EvaluatedAt: now, ExemptKeyIDs: []int64{}}, nil
}

func (kongDispatchPausedRepo) PutKongDispatchBudget(context.Context, service.KongDispatchBudgetSetting) (bool, *service.KongDispatchBudgetSetting, error) {
	return false, nil, nil
}

func (kongDispatchPausedRepo) SumKongDispatchSpend(context.Context, time.Time, []int64, int64) (float64, int64, error) {
	return 0, 0, nil
}

func kongStartPausedDispatchBudget(t *testing.T) time.Time {
	t.Helper()
	next := time.Now().Add(6 * time.Hour).UTC().Truncate(time.Second)
	b := service.NewKongDispatchBudget(kongDispatchPausedRepo{next: next})
	b.Start(context.Background())
	t.Cleanup(b.Stop)
	return next
}

// 放行额度暂停时，受约束的 key 在 Responses 上拿到“用量已用完”，恢复时刻是预计下次评估。
func TestKongDispatchBudgetPausedOnResponsesHTTP(t *testing.T) {
	next := kongStartPausedDispatchBudget(t)
	rec := kongUsageLimitHTTPCase(t, "/v1/responses", `{"model":"gpt-5.4","stream":true,"input":"hi"}`, []bool{true},
		(*OpenAIGatewayHandler).Responses)
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	body := rec.Body.Bytes()
	require.Equal(t, service.KongUsageLimitType, gjson.GetBytes(body, "error.type").String())
	require.Equal(t, service.KongUsageLimitCode, gjson.GetBytes(body, "error.code").String())
	require.Equal(t, next.Unix(), gjson.GetBytes(body, "error.resets_at").Int())
	require.NotEmpty(t, rec.Header().Get("Retry-After"))
}

// 长连接建立时就被放行额度拒绝：关闭前先发“用量已用完”的错误事件。
func TestKongDispatchBudgetPausedOnWebSocketConnect(t *testing.T) {
	kongStartPausedDispatchBudget(t)
	for _, mode := range []string{service.OpenAIWSIngressModePassthrough, service.OpenAIWSIngressModeCtxPool} {
		t.Run(mode, func(t *testing.T) {
			runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				firstPayload: `{"type":"response.create","model":"gpt-5.1"}`,
				ingressMode:  mode, firstFrameCloseExpected: true, closeReason: "billing check failed",
				kongUsageLimitEvent: true,
			})
		})
	}
}
