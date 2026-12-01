package admin

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// 账号指纹测试的管理端点（fork 专有，设计见 DESIGN-openai-fingerprint-test.md）。

// kongFingerprintKeepAlive 是 SSE 保活的间隔：一份挑战可以跑一两分钟而没有任何进度事件，保活让反向代理
// 的空闲超时不至于在那期间断开连接。
const kongFingerprintKeepAlive = 15 * time.Second

// KongFingerprintHandler 处理账号指纹测试与指纹巡测。tester 为 nil（指纹库不可用）时测试端点返回 503；巡测没开时
// 状态端点返回 enabled: false，导出端点照常可用。
type KongFingerprintHandler struct {
	tester  *service.KongFingerprintTester
	monitor *service.KongFingerprintMonitor
	records service.KongFPRecordsReader
}

// SetMonitor 接上指纹巡测（可以为 nil）与测试记录的导出。
func (h *KongFingerprintHandler) SetMonitor(monitor *service.KongFingerprintMonitor, records service.KongFPRecordsReader) {
	h.monitor, h.records = monitor, records
}

// NewKongFingerprintHandler 创建处理器。
func NewKongFingerprintHandler(tester *service.KongFingerprintTester) *KongFingerprintHandler {
	return &KongFingerprintHandler{tester: tester}
}

// Targets 列出可选的目标模型。
// GET /api/v1/admin/kong/fingerprint/targets
func (h *KongFingerprintHandler) Targets(c *gin.Context) {
	if h == nil || h.tester == nil {
		response.Error(c, http.StatusServiceUnavailable, "指纹库不可用")
		return
	}
	response.Success(c, gin.H{"targets": h.tester.Targets()})
}

type kongFingerprintTestRequest struct {
	Model string `json:"model"`
}

// Test 对一个账号发起指纹测试，以 SSE 推送进度与结论。
// POST /api/v1/admin/accounts/:id/kong-fingerprint-test
func (h *KongFingerprintHandler) Test(c *gin.Context) {
	if h == nil || h.tester == nil {
		response.Error(c, http.StatusServiceUnavailable, "指纹库不可用")
		return
	}
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}
	var req kongFingerprintTestRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request body")
		return
	}
	run, err := h.tester.Begin(c.Request.Context(), accountID, req.Model)
	switch {
	case errors.Is(err, service.ErrKongFingerprintTarget):
		response.BadRequest(c, err.Error())
		return
	case errors.Is(err, service.ErrKongFingerprintAccount):
		response.Error(c, http.StatusNotFound, err.Error())
		return
	case errors.Is(err, service.ErrKongFingerprintBusy):
		response.Error(c, http.StatusConflict, err.Error())
		return
	case err != nil:
		response.Error(c, http.StatusInternalServerError, err.Error())
		return
	}

	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Flush()

	// 事件由执行协程产出、在这里统一写出：保活与事件共用一个写者，不会交错。管理员断开后写会失败，
	// 照旧读完事件——执行协程看到 ctx 取消会很快收尾，读完才不会让它卡在发送上。
	events := make(chan service.KongFingerprintTestEvent, 8)
	go func() {
		defer close(events)
		run.Execute(c.Request.Context(), func(e service.KongFingerprintTestEvent) { events <- e })
	}()
	keepAlive := time.NewTicker(kongFingerprintKeepAlive)
	defer keepAlive.Stop()
	for {
		select {
		case event, ok := <-events:
			if !ok {
				return
			}
			payload, err := json.Marshal(event)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(c.Writer, "data: %s\n\n", payload); err == nil {
				c.Writer.Flush()
			}
		case <-keepAlive.C:
			if _, err := fmt.Fprint(c.Writer, ": keepalive\n\n"); err == nil {
				c.Writer.Flush()
			}
		}
	}
}

// MonitorStatus 返回指纹巡测的状态（设计见 DESIGN-openai-fingerprint-monitor.md §5）。
// GET /api/v1/admin/kong/fingerprint/monitor
func (h *KongFingerprintHandler) MonitorStatus(c *gin.Context) {
	if h == nil || h.monitor == nil {
		response.Success(c, service.KongFPMStatus{GeneratedAt: time.Now().UTC(), Accounts: []service.KongFPMAccountStatus{},
			Recent: []service.KongFPMEvent{}})
		return
	}
	response.Success(c, h.monitor.Status())
}

// Records 导出开始已超过 1 小时的测试，连同全部份，给离线分析用。按 (started_at, verification_id) 翻页：next 是下一页的
// after_started、after_id，为空表示取完了。limit 缺省 200，超过 1000 按 1000。
// GET /api/v1/admin/kong/fingerprint/records?origin=&account_id=&model=&after_started=&after_id=&limit=
func (h *KongFingerprintHandler) Records(c *gin.Context) {
	if h == nil || h.records == nil {
		response.Error(c, http.StatusServiceUnavailable, "测试记录不可用")
		return
	}
	f := service.KongFPRecordFilter{Origin: c.Query("origin"), Model: c.Query("model"), AfterID: c.Query("after_id"),
		Limit: service.KongFPRecordsDefaultLimit}
	if v := c.Query("account_id"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id <= 0 {
			response.BadRequest(c, "account_id 不合法")
			return
		}
		f.AccountID = id
	}
	if v := c.Query("after_started"); v != "" || f.AfterID != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil || f.AfterID == "" {
			response.BadRequest(c, "after_started（RFC3339 时刻）与 after_id 要一起给，取上一页 next 里的两个值")
			return
		}
		f.AfterStarted = t
	}
	if v := c.Query("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			response.BadRequest(c, "limit 不合法")
			return
		}
		f.Limit = min(n, service.KongFPRecordsMaxLimit)
	}
	records, err := h.records.ListFingerprintRecords(c.Request.Context(), f)
	if err != nil {
		response.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	out := gin.H{"records": records}
	if n := len(records); n > 0 && n >= f.Limit {
		last := records[n-1]
		out["next"] = gin.H{"after_started": last.StartedAt.UTC().Format(time.RFC3339Nano), "after_id": last.VerificationID}
	}
	response.Success(c, out)
}

// MonitorSlots 返回这段时间里的平时时隙（原定时刻、结果、测试或跳过原因），纳入与移出由时隙推出。
// GET /api/v1/admin/kong/fingerprint/monitor/slots?since=&until=
func (h *KongFingerprintHandler) MonitorSlots(c *gin.Context) {
	if h == nil || h.records == nil {
		response.Error(c, http.StatusServiceUnavailable, "测试记录不可用")
		return
	}
	since, err1 := time.Parse(time.RFC3339Nano, c.Query("since"))
	until, err2 := time.Parse(time.RFC3339Nano, c.Query("until"))
	if err1 != nil || err2 != nil || !since.Before(until) {
		response.BadRequest(c, "since、until 要是 RFC3339 时刻，且 since 早于 until")
		return
	}
	slots, err := h.records.ListMonitorSlots(c.Request.Context(), since, until)
	if err != nil {
		response.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	response.Success(c, gin.H{"slots": slots})
}
