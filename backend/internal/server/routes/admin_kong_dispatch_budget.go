package routes

import (
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/gin-gonic/gin"
)

// registerKongDispatchBudgetRoutes 注册其他用途共用的放行额度的管理端点（fork 专有，设计见工作区 DESIGN-work-reserve.md 第 3.1 节）。
func registerKongDispatchBudgetRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	admin.GET("/kong/dispatch-budget", h.Admin.KongDispatchBudget.Get)
	admin.PUT("/kong/dispatch-budget", h.Admin.KongDispatchBudget.Put)
}
