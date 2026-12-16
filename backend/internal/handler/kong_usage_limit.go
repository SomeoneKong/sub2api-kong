package handler

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
)

// kongWriteUsageLimit 把 Responses HTTP 请求上额度类的拒绝写成 Codex 认得的“用量已用完”（见 service.KongUsageLimit）。
// 不是额度类错误、或响应已经开始流式输出（排队心跳、compact 保活先提交了响应头）时什么也不写，返回 false，由调用方
// 照旧处理。
func (h *OpenAIGatewayHandler) kongWriteUsageLimit(c *gin.Context, err error, streamStarted bool) bool {
	now := time.Now()
	ul, ok := service.KongUsageLimitFromError(err, now)
	if !ok || streamStarted || service.StopOpenAICompactSSEKeepaliveCommitted(c) {
		return false
	}
	if secs := ul.RetryAfterSeconds(now); secs > 0 {
		c.Header("Retry-After", strconv.Itoa(secs))
	}
	c.Data(http.StatusTooManyRequests, "application/json; charset=utf-8", ul.HTTPBody(now))
	return true
}

// kongWriteUsageLimitWS 在 Responses 长连接上，关闭连接或拒绝这一轮之前，把额度类的拒绝作为错误事件发给客户端。
// 不是额度类错误时什么也不发。
func kongWriteUsageLimitWS(ctx context.Context, conn *coderws.Conn, err error) {
	if conn == nil {
		return
	}
	now := time.Now()
	ul, ok := service.KongUsageLimitFromError(err, now)
	if !ok {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = conn.Write(writeCtx, coderws.MessageText, ul.WSEvent(now))
}
