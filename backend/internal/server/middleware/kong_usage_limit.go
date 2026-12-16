package middleware

import (
	"net/http"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// kongAbortWithUsageLimitForResponses 在 Responses 端点上把额度类的拒绝写成 Codex 认得的“用量已用完”（见
// service.KongUsageLimit）。不是 Responses 端点或不是额度类错误时什么也不写，返回 false，由调用方照旧处理。
func kongAbortWithUsageLimitForResponses(c *gin.Context, err error) bool {
	if !isOpenAICompatibleAPIKeyRequest(c) {
		return false
	}
	now := time.Now()
	ul, ok := service.KongUsageLimitFromError(err, now)
	if !ok {
		return false
	}
	if secs := ul.RetryAfterSeconds(now); secs > 0 {
		c.Header("Retry-After", strconv.Itoa(secs))
	}
	c.Data(http.StatusTooManyRequests, "application/json; charset=utf-8", ul.HTTPBody(now))
	c.Abort()
	return true
}
