package routes

import (
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/gin-gonic/gin"
)

// registerKongFingerprintRoutes 注册账号指纹测试、换指纹库与指纹巡测的管理端点（fork 专有，设计见 DESIGN-openai-fingerprint-test.md、
// DESIGN-openai-fingerprint-monitor.md）。
func registerKongFingerprintRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	admin.GET("/kong/fingerprint/targets", h.Admin.KongFingerprint.Targets)
	admin.POST("/accounts/:id/kong-fingerprint-test", h.Admin.KongFingerprint.Test)
	// 换指纹库（DESIGN-openai-fingerprint-test.md §3）
	admin.POST("/kong/fingerprint/bank/reload", h.Admin.KongFingerprint.BankReload)
	// 指纹巡测（DESIGN-openai-fingerprint-monitor.md §5）
	admin.GET("/kong/fingerprint/monitor", h.Admin.KongFingerprint.MonitorStatus)
	admin.GET("/kong/fingerprint/monitor/slots", h.Admin.KongFingerprint.MonitorSlots)
	admin.GET("/kong/fingerprint/monitor/episodes", h.Admin.KongFingerprint.MonitorEpisodes)
	admin.GET("/kong/fingerprint/records", h.Admin.KongFingerprint.Records)
}
