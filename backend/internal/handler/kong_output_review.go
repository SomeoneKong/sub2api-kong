package handler

import (
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// kongOpsStreamFailedFallback 是终止帧过大、读不到上游提示时错误日志用的笼统说法。
const kongOpsStreamFailedFallback = "upstream stream failed"

// kongAttachStreamAttempts 把失败尝试的记录（service/kong_output_review.go）附到已经组装好的错误日志上，并在日志没读到上游
// 提示时补上原文。只在入队前调用：要不要记、状态码与分类都已经定了，这里不改。
func kongAttachStreamAttempts(c *gin.Context, entry *service.OpsInsertErrorLogInput) {
	kongAddStreamAttempts(entry, service.KongFailedStreams(c))
}

// kongAddStreamAttempts 是上面那个的主体。cyber_policy 的错误日志在另一个 goroutine 里组装，先在请求里取好记录再传进来。
func kongAddStreamAttempts(entry *service.OpsInsertErrorLogInput, failed []service.KongFailedStream) *service.OpsInsertErrorLogInput {
	if entry == nil || len(failed) == 0 {
		return entry
	}
	entry.UpstreamErrors = service.KongMergeFailedStreams(entry.UpstreamErrors, failed)
	if entry.ErrorMessage == kongOpsStreamFailedFallback && failed[len(failed)-1].Event.Message == service.KongRequestBlockedMessage {
		entry.ErrorMessage = service.KongRequestBlockedMessage
	}
	return entry
}
