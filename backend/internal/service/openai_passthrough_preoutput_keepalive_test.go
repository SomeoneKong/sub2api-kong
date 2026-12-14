package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 这一组守住的是「首个可见输出之前下游不再静默」这条性质。
//
// 透传路径的 pendingLines 会把 response.created / response.in_progress 全部扣住，
// 于是首个可见输出之前下游一个字节都收不到，连 HTTP 响应头都不会提交。推理模型
// 思考数百秒时，中间层代理会按空闲超时把连接判死。Forward 路径早就用心跳解决了
// 这个问题（见 openai_gateway_response_handling.go 中 lastDownstreamWriteAt 的注释），
// 透传路径漏了。

func newPassthroughKeepaliveTestContext(t *testing.T) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	// 刻意【不】调用 MarkOpenAICompactClientStream：普通 /v1/responses 透传不带
	// compact 标记，这正是它此前拿不到心跳的原因。
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	return c, rec
}

// startOpenAISSEKeepalive 必须在【没有】compact 标记时也能启动 ——
// 否则普通透传请求依旧静默。
func TestStartOpenAISSEKeepalive_WorksWithoutCompactMarker(t *testing.T) {
	c, rec := newPassthroughKeepaliveTestContext(t)

	// 对照:带 compact 标记检查的入口在这里应当直接 no-op。
	stop := StartOpenAICompactSSEKeepalive(c, keepaliveTestInterval)
	waitForKeepaliveBeats()
	stop()
	require.Zero(t, rec.Body.Len(), "无 compact 标记时 StartOpenAICompactSSEKeepalive 应当 no-op")

	// 内部入口不检查标记,应当真的开始打拍。
	c, rec = newPassthroughKeepaliveTestContext(t)
	stop = startOpenAISSEKeepalive(c, keepaliveTestInterval)
	defer stop()
	waitForKeepaliveBeats()

	require.True(t, StopOpenAICompactSSEKeepaliveCommitted(c), "心跳应当提交响应头")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
	require.Equal(t, "no", rec.Header().Get("X-Accel-Buffering"))
	require.Contains(t, rec.Body.String(), ": keepalive\n\n")
}

// Codex 的流空闲计时只被解析出来的事件重置，注释不算：发给 Codex 的每一拍都必须是
// 保活事件，且同样不计入语义输出，pre-output failover 照常可用。
func TestStartOpenAISSEKeepalive_CodexClientGetsKeepaliveEvents(t *testing.T) {
	for name, header := range map[string][2]string{
		"user agent": {"User-Agent", "codex_exec/0.177.3 (Mac OS 26.1.0; arm64) unknown (codex_exec; 0.177.3)"},
		"originator": {"originator", "codex-tui"},
	} {
		t.Run(name, func(t *testing.T) {
			c, rec := newPassthroughKeepaliveTestContext(t)
			c.Request.Header.Set(header[0], header[1])
			stop := startOpenAISSEKeepalive(c, keepaliveTestInterval)
			defer stop()
			waitForKeepaliveBeats()

			require.True(t, StopOpenAICompactSSEKeepaliveCommitted(c), "心跳应当提交响应头")
			body := rec.Body.String()
			require.NotEmpty(t, body)
			require.Empty(t, strings.ReplaceAll(body, "event: keepalive\ndata: {\"type\":\"keepalive\"}\n\n", ""))
			require.Equal(t, -1, OpenAICompactKeepaliveAdjustedWrittenSize(c), "保活事件不算语义输出")
		})
	}
}

// 上游卡死时不能让 Codex 永远等下去：超过上限改回注释，由客户端的空闲上限收掉。
// 计时是请求级的，换号重试不重新起算。
func TestOpenAISSEKeepaliveFrame_EventsStopAfterLimit(t *testing.T) {
	c, _ := newPassthroughKeepaliveTestContext(t)
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.177.3")
	startOpenAISSEKeepalive(c, time.Hour)()
	start := openAICompactSSEKeepaliveAccountingFor(c).startedAt
	time.Sleep(time.Millisecond)
	startOpenAISSEKeepalive(c, time.Hour)()
	value, _ := c.Get(openAICompactSSEKeepaliveKey)
	k, ok := value.(*openAICompactSSEKeepalive)
	require.True(t, ok)
	require.Equal(t, start, k.accounting.startedAt, "第二次尝试沿用第一次的起点")

	require.Equal(t, openAISSEKeepaliveEvent, k.frame(start.Add(30*time.Second)))
	require.Equal(t, openAISSEKeepaliveEvent, k.frame(start.Add(openAISSEKeepaliveEventLimit)))
	require.Equal(t, openAISSEKeepaliveComment, k.frame(start.Add(openAISSEKeepaliveEventLimit+time.Second)))

	k.codexClient = false
	require.Equal(t, openAISSEKeepaliveComment, k.frame(start.Add(30*time.Second)))
}

// 🔴 最要紧的一条:心跳字节【不得】把请求判成「已向客户端写出语义响应」，
// 否则上游 429/5xx 时不再换号 —— 这正是 #3887 加固的那条不变量，
// 透传路径的 pre-output failover 完全依赖它。
func TestPassthroughKeepaliveDoesNotBlockPreOutputFailover(t *testing.T) {
	c, rec := newPassthroughKeepaliveTestContext(t)
	stop := startOpenAISSEKeepalive(c, keepaliveTestInterval)
	defer stop()
	waitForKeepaliveBeats()
	require.True(t, StopOpenAICompactSSEKeepaliveCommitted(c))
	require.NotZero(t, rec.Body.Len(), "前提:心跳确实写出了字节")

	// 只有心跳字节时,仍应判定为「尚未向客户端输出」。
	require.False(t, openAIStreamClientOutputStarted(c, false),
		"心跳字节不构成语义输出,pre-output failover 必须仍然可用")

	// 写出一条真实事件之后,判定才翻转。
	_, err := c.Writer.Write([]byte("data: {\"type\":\"response.output_text.delta\"}\n\n"))
	require.NoError(t, err)
	require.True(t, openAIStreamClientOutputStarted(c, false),
		"真实语义输出之后应当判定为已输出")
}

// 停拍之后不得再有心跳字节写出 —— 主循环接管 ResponseWriter 的前提。
func TestPassthroughKeepaliveStopsBeforeHandingOverWriter(t *testing.T) {
	c, rec := newPassthroughKeepaliveTestContext(t)
	stop := startOpenAISSEKeepalive(c, keepaliveTestInterval)
	waitForKeepaliveBeats()
	stop()

	before := rec.Body.String()
	waitForKeepaliveBeats()
	require.Equal(t, before, rec.Body.String(), "停拍后不应再有字节写出")

	// 停拍后主循环写出的内容不应被心跳穿插。
	_, err := c.Writer.Write([]byte("data: real\n\n"))
	require.NoError(t, err)
	waitForKeepaliveBeats()
	require.True(t, strings.HasSuffix(rec.Body.String(), "data: real\n\n"),
		"停拍后写入应当是响应体的最后一段")
}

// interval<=0(配置禁用)时行为与改动前完全一致:一个字节都不写。
func TestPassthroughKeepaliveDisabledKeepsWriterUntouched(t *testing.T) {
	c, rec := newPassthroughKeepaliveTestContext(t)
	stop := startOpenAISSEKeepalive(c, 0)
	waitForKeepaliveBeats()
	stop()
	require.Zero(t, rec.Body.Len())
	require.False(t, StopOpenAICompactSSEKeepaliveCommitted(c))
	_ = time.Now
}

// overlapRecorder 记录是否有两次写入同时进入 writer；写终止帧时故意停一会儿，让下一拍心跳落在写入期间。
type overlapRecorder struct {
	*httptest.ResponseRecorder
	mu         sync.Mutex
	active     atomic.Int32
	overlapped atomic.Bool
	beatSeen   chan struct{}
}

func (r *overlapRecorder) Write(p []byte) (int, error) {
	if r.active.Add(1) > 1 {
		r.overlapped.Store(true)
	}
	defer r.active.Add(-1)
	if strings.Contains(string(p), "response.created") || strings.Contains(string(p), "response.failed") {
		time.Sleep(1500 * time.Millisecond)
	}
	r.mu.Lock()
	n, err := r.ResponseRecorder.Write(p)
	r.mu.Unlock()
	if strings.HasPrefix(string(p), ":") {
		select {
		case r.beatSeen <- struct{}{}:
		default:
		}
	}
	return n, err
}

// 上游打过心跳后只发一个不可重试的裸 error 就 EOF：合成 response.failed 之前必须先停拍，
// 否则心跳 goroutine 会与终止帧并发写同一个 writer。
func TestPassthroughSynthesizedTerminalStopsKeepaliveFirst(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := &overlapRecorder{ResponseRecorder: httptest.NewRecorder(), beatSeen: make(chan struct{}, 1)}
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{
		MaxLineSize:             defaultMaxLineSize,
		StreamKeepaliveInterval: 1,
	}}}
	account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}

	body, pw := io.Pipe()
	t.Cleanup(func() { _ = body.Close() })
	var noBeat atomic.Bool
	go func() {
		_, _ = io.WriteString(pw, "event: response.created\n"+
			`data: {"type":"response.created","response":{"id":"resp_1"}}`+"\n\n")
		select {
		case <-rec.beatSeen:
		case <-time.After(10 * time.Second):
			noBeat.Store(true)
		}
		_, _ = io.WriteString(pw, "event: error\n"+
			`data: {"type":"error","error":{"type":"invalid_request_error","code":"invalid_prompt","message":"bad request"}}`+"\n\n")
		_ = pw.Close()
	}()
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: body}

	_, _ = svc.handleStreamingResponsePassthrough(c.Request.Context(), resp, c, account, time.Now(), "model", "model")
	require.False(t, noBeat.Load(), "前提：上游报错之前心跳至少打过一拍")
	require.Contains(t, rec.Body.String(), "response.failed", "前提：走到了合成终止帧")
	require.False(t, rec.overlapped.Load(), "终止帧与心跳并发写了同一个 writer")
	before := rec.Body.String()
	time.Sleep(1200 * time.Millisecond)
	require.Equal(t, before, rec.Body.String(), "终止帧之后不应再有心跳")
}
