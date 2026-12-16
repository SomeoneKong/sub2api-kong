package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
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

// kongReadPastUsageLimitEvent 读下一帧；want 时这一帧必须是“用量已用完”的错误事件（window 为它的窗口分钟数，0 表示不该带），
// 再读一帧返回它的错误。
func kongReadPastUsageLimitEvent(t *testing.T, ctx context.Context, conn *coderws.Conn, want bool, window int) error {
	t.Helper()
	_, frame, err := conn.Read(ctx)
	if !want {
		return err
	}
	require.NoError(t, err, "expected a usage limit error event before the close")
	require.Equal(t, "error", gjson.GetBytes(frame, "type").String())
	require.EqualValues(t, http.StatusTooManyRequests, gjson.GetBytes(frame, "status").Int())
	require.Equal(t, service.KongUsageLimitType, gjson.GetBytes(frame, "error.type").String())
	require.Equal(t, service.KongUsageLimitCode, gjson.GetBytes(frame, "error.code").String())
	if window > 0 {
		require.EqualValues(t, window, gjson.GetBytes(frame, "error.limit_window_minutes").Int())
	} else {
		require.False(t, gjson.GetBytes(frame, "error.limit_window_minutes").Exists())
	}
	_, _, err = conn.Read(ctx)
	return err
}

// 长连接在建立时的额度检查就被拒：关闭前先发“用量已用完”的错误事件。
func TestKongResponsesWebSocketConnectTimeUsageLimit(t *testing.T) {
	for _, mode := range []string{service.OpenAIWSIngressModePassthrough, service.OpenAIWSIngressModeCtxPool} {
		t.Run(mode, func(t *testing.T) {
			runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				firstPayload: `{"type":"response.create","model":"gpt-5.1"}`,
				ingressMode:  mode, simpleModeRejectAtRead: 1, firstFrameCloseExpected: true, closeReason: "billing check failed",
				kongUsageLimitEvent: true, kongUsageLimitWindow: 300,
			})
		})
	}
}

// kongUsageLimitHTTPCase 让 key 的 5 小时限额在第一次检查就用完（简易模式按库里的读数判限），经真实的 Responses 处理器发请求。
// userSeq 是取用户槽的结果序列：先失败再成功时进入排队，排队心跳会先提交响应头。
func kongUsageLimitHTTPCase(t *testing.T, path, body string, userSeq []bool, serve func(*OpenAIGatewayHandler, *gin.Context)) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.177.4 (Ubuntu 24.4.0; x86_64) xterm-256color")
	groupID := int64(1)
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 10, GroupID: &groupID, Group: &service.Group{ID: groupID}, User: &service.User{ID: 20}, RateLimit5h: 1})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 20, Concurrency: 1})

	billing := service.NewBillingCacheService(nil, nil, nil, &simpleModeWSRateLimitRepo{rejectAt: 1}, nil, nil,
		&config.Config{RunMode: config.RunModeSimple, SimpleModeKeyRateLimitEnabled: true}, nil)
	t.Cleanup(billing.Stop)
	cache := &helperConcurrencyCacheStub{userSeq: userSeq, waitAllowed: true}
	h := &OpenAIGatewayHandler{
		gatewayService:      &service.OpenAIGatewayService{},
		billingCacheService: billing,
		apiKeyService:       &service.APIKeyService{},
		concurrencyHelper:   NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatComment, 20*time.Millisecond),
		cfg:                 &config.Config{},
	}
	serve(h, c)
	return rec
}

func TestKongResponsesHTTPUsageLimit(t *testing.T) {
	rec := kongUsageLimitHTTPCase(t, "/v1/responses", `{"model":"gpt-5.4","stream":true,"input":"hi"}`, []bool{true},
		(*OpenAIGatewayHandler).Responses)
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	body := rec.Body.Bytes()
	require.True(t, gjson.ValidBytes(body), "body: %s", body)
	require.Equal(t, service.KongUsageLimitType, gjson.GetBytes(body, "error.type").String())
	require.Equal(t, service.KongUsageLimitCode, gjson.GetBytes(body, "error.code").String())
	require.EqualValues(t, 300, gjson.GetBytes(body, "error.limit_window_minutes").Int())
	require.False(t, gjson.GetBytes(body, "error.resets_at").Exists())
	require.Empty(t, rec.Header().Get("Retry-After"))
}

// 排队心跳已提交响应头：不用新回包，照旧在流里以 response.failed 结束，只有这一个终止事件，后面不追加 JSON。
func TestKongResponsesHTTPUsageLimitAfterQueuePing(t *testing.T) {
	rec := kongUsageLimitHTTPCase(t, "/v1/responses", `{"model":"gpt-5.4","stream":true,"input":"hi"}`, []bool{false, true},
		(*OpenAIGatewayHandler).Responses)
	out := rec.Body.String()
	require.True(t, strings.HasPrefix(out, ":\n\n"), "这条用例要让排队心跳最先写出: %q", out)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotContains(t, out, service.KongUsageLimitType)
	require.Equal(t, 1, strings.Count(out, `"type":"response.failed"`), out)
	for _, line := range strings.Split(out, "\n") {
		ok := line == "" || strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") || strings.HasPrefix(line, "data:")
		require.True(t, ok, "流里不该出现 SSE 以外的内容: %q", line)
	}
}

func TestKongResponsesInputTokensUsageLimit(t *testing.T) {
	rec := kongUsageLimitHTTPCase(t, "/v1/responses/input_tokens", `{"model":"gpt-5.4","input":"hi"}`, nil,
		(*OpenAIGatewayHandler).ResponsesInputTokens)
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Equal(t, service.KongUsageLimitType, gjson.GetBytes(rec.Body.Bytes(), "error.type").String())
	require.Equal(t, service.KongUsageLimitCode, gjson.GetBytes(rec.Body.Bytes(), "error.code").String())
}

func TestKongWriteUsageLimitLeavesOtherErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	h := &OpenAIGatewayHandler{}
	require.False(t, h.kongWriteUsageLimit(c, service.ErrInsufficientBalance, false))
	require.False(t, h.kongWriteUsageLimit(c, service.ErrAPIKeyRateLimit5hExceeded, true))
	require.False(t, c.Writer.Written())
	require.Empty(t, rec.Body.String())
}

// 运维错误日志按回包的 type / code 归类：这些拒绝要归为本地的业务限制、P3，不能落成内部错误。
func TestKongUsageLimitOpsClassification(t *testing.T) {
	parsed := parseOpsErrorResponse(service.KongUsageLimit{Message: "api key 5小时限额已用完"}.HTTPBody(time.Now()))
	errType := normalizeOpsErrorType(parsed.ErrorType, parsed.Code)
	require.Equal(t, "subscription_error", errType)
	require.Equal(t, "P3", classifyOpsSeverity(errType, http.StatusTooManyRequests))
	require.Equal(t, "request", classifyOpsPhase(errType, parsed.Message, parsed.Code))
	require.True(t, isOpsLocalBusinessLimitError(parsed.Code, strings.ToLower(parsed.Message)))
}

// compact 保活已经提交响应头（streamStarted 仍为 false）：不写新回包，交给调用方在流里结束；没心跳过时照常回 429。
func TestKongWriteUsageLimitCompactKeepalive(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &OpenAIGatewayHandler{}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, EndpointResponses, nil)
	service.MarkOpenAICompactClientStream(c)
	stop := service.StartOpenAICompactSSEKeepalive(c, 5*time.Millisecond)
	defer stop()
	require.Eventually(t, c.Writer.Written, time.Second, time.Millisecond)
	require.False(t, h.kongWriteUsageLimit(c, service.ErrAPIKeyRateLimit5hExceeded, false))
	require.NotContains(t, rec.Body.String(), service.KongUsageLimitType)

	rec = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, EndpointResponses, nil)
	service.MarkOpenAICompactClientStream(c)
	stop2 := service.StartOpenAICompactSSEKeepalive(c, time.Hour)
	defer stop2()
	require.True(t, h.kongWriteUsageLimit(c, service.ErrAPIKeyRateLimit5hExceeded, false))
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.True(t, gjson.ValidBytes(rec.Body.Bytes()), rec.Body.String())
	require.Equal(t, service.KongUsageLimitType, gjson.GetBytes(rec.Body.Bytes(), "error.type").String())
}
