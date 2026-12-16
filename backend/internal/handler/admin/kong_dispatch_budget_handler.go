package admin

import (
	"errors"
	"net/http"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// KongDispatchBudgetHandler 是其他用途共用的放行额度的管理端点（fork 专有，设计见工作区 DESIGN-work-reserve.md 第 3.1 节）。
type KongDispatchBudgetHandler struct{}

// NewKongDispatchBudgetHandler 创建放行额度的管理端点；组件取正在生效的那个。
func NewKongDispatchBudgetHandler() *KongDispatchBudgetHandler {
	return &KongDispatchBudgetHandler{}
}

// Get 读回当前设置、从起算时刻起的累计、剩余、恢复时刻与此刻是否在拒绝受约束的 key。
// GET /api/v1/admin/kong/dispatch-budget
func (h *KongDispatchBudgetHandler) Get(c *gin.Context) {
	b := service.KongCurrentDispatchBudget()
	if b == nil {
		response.Error(c, http.StatusServiceUnavailable, "放行额度组件未启用")
		return
	}
	response.Success(c, b.View())
}

type kongDispatchBudgetPutRequest struct {
	State        string    `json:"state"`
	BudgetUSD    *float64  `json:"budget_usd"`
	StartAt      time.Time `json:"start_at"`
	NextEvalAt   time.Time `json:"next_eval_at"`
	EvaluatedAt  time.Time `json:"evaluated_at"`
	ExemptKeyIDs []int64   `json:"exempt_key_ids"`
}

// Put 整体替换设置。评估时刻不比当前的新（且不是同一轮改设暂停）时返回 409 与当前的设置；与当前完全相同时按成功返回。
// PUT /api/v1/admin/kong/dispatch-budget
func (h *KongDispatchBudgetHandler) Put(c *gin.Context) {
	b := service.KongCurrentDispatchBudget()
	if b == nil {
		response.Error(c, http.StatusServiceUnavailable, "放行额度组件未启用")
		return
	}
	var req kongDispatchBudgetPutRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, http.StatusBadRequest, "请求体不是合法的 JSON："+err.Error())
		return
	}
	if req.BudgetUSD == nil || req.ExemptKeyIDs == nil {
		response.Error(c, http.StatusBadRequest, "budget_usd 与 exempt_key_ids 必填（豁免名单为空时传 []）")
		return
	}
	s, err := service.NormalizeKongDispatchBudgetSetting(service.KongDispatchBudgetSetting{
		State: req.State, BudgetUSD: *req.BudgetUSD, StartAt: req.StartAt, NextEvalAt: req.NextEvalAt,
		EvaluatedAt: req.EvaluatedAt, ExemptKeyIDs: req.ExemptKeyIDs,
	})
	if err != nil {
		response.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := b.Put(c.Request.Context(), s); err != nil {
		if errors.Is(err, service.ErrKongDispatchStale) {
			c.JSON(http.StatusConflict, gin.H{"code": http.StatusConflict, "message": err.Error(), "data": b.View()})
			return
		}
		response.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	response.Success(c, b.View())
}
