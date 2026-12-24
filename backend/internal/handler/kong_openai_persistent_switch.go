package handler

import (
	"context"
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// kongRejectPersistentUnavailable 在 persistent 请求选不到号、且候选账号全都不接时写明原因并返回 true；不降档。
func (h *OpenAIGatewayHandler) kongRejectPersistentUnavailable(c *gin.Context, selectionCtx context.Context, groupID *int64, model string, capability service.OpenAIEndpointCapability, platform string, streamStarted bool) bool {
	if !h.gatewayService.KongPersistentUnavailable(selectionCtx, groupID, model, capability, platform) {
		return false
	}
	service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalModelConfiguration)
	h.handleStreamingAwareError(c, http.StatusBadRequest, "invalid_request_error", service.KongPersistentDisabledMessage, streamStarted)
	return true
}
