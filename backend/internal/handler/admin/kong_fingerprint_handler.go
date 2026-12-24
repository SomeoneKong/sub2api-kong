package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// 账号指纹测试的管理端点（fork 专有，设计见 DESIGN-openai-fingerprint-test.md）。

// kongFingerprintKeepAlive 是 SSE 保活的间隔：一份挑战可以跑一两分钟而没有任何进度事件，保活让反向代理
// 的空闲超时不至于在那期间断开连接。
const kongFingerprintKeepAlive = 15 * time.Second

// KongFingerprintHandler 处理账号指纹测试、换指纹库与指纹巡测。tester 为 nil（指纹库不可用）时测试与换库端点返回 503；
// 巡测没开时状态端点返回 enabled: false，导出端点照常可用。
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

// kongFingerprintBankReloadMaxBody 是换库请求体的上限：只有一个 source 字段。
const kongFingerprintBankReloadMaxBody = 4 << 10

// kongFingerprintBankSource 解析换库请求体。省略请求体（或只有空白）时是 candidate；有请求体时必须恰好是 {"source": ...}：
// 只有一个成员，键逐字是 source（区分大小写，重复也不行），值是字符串 candidate、prev、embedded 之一，后面没有别的内容。
// 写错字段名、大小写不同、重复键、显式空值或类型不对的请求不能落到"批准候选"上。
func kongFingerprintBankSource(r io.Reader) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(r, kongFingerprintBankReloadMaxBody+1))
	if err != nil {
		return "", err
	}
	if len(raw) > kongFingerprintBankReloadMaxBody {
		return "", errors.New("请求体过大")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return service.KongFPBankSourceCandidate, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return "", errors.New("请求体要是一个 JSON 对象")
	}
	source, seen := "", false
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		key, _ := tok.(string)
		switch {
		case key != "source":
			return "", fmt.Errorf("不认识的字段 %q", key)
		case seen:
			return "", errors.New("source 重复")
		}
		var value any
		if err := dec.Decode(&value); err != nil {
			return "", err
		}
		s, ok := value.(string)
		if !ok {
			return "", errors.New("source 要是字符串")
		}
		source, seen = s, true
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return "", errors.New("请求体要是一个 JSON 对象")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", errors.New("请求体只能是一个 JSON 对象")
	}
	switch {
	case !seen:
		return "", errors.New("缺少 source")
	case source == service.KongFPBankSourceCandidate, source == service.KongFPBankSourcePrev, source == service.KongFPBankSourceEmbedded:
		return source, nil
	}
	return "", service.ErrKongFPBankSource
}

// BankReload 换指纹库（设计见 DESIGN-openai-fingerprint-test.md §3）。请求体 {"source": ...}：candidate 批准目录里的 bank.next.json，
// prev 回滚到 bank.prev.json，embedded 回到内置库；省略请求体等于 candidate。请求体不合法 400；返回换前换后的库与巡测、哨兵
// 相对新库的状态；库本身无效 422（文件与现行库都不变），没配置外部库、配置错误或没有上一版 409。
// POST /api/v1/admin/kong/fingerprint/bank/reload
func (h *KongFingerprintHandler) BankReload(c *gin.Context) {
	if h == nil || h.tester == nil {
		response.Error(c, http.StatusServiceUnavailable, "指纹库不可用")
		return
	}
	source, err := kongFingerprintBankSource(c.Request.Body)
	if err != nil {
		response.BadRequest(c, "请求体不合法："+err.Error()+`；要么省略，要么是 {"source": "candidate" | "prev" | "embedded"}`)
		return
	}
	res, err := h.tester.Banks().Reload(source)
	var invalid *service.KongFPBankInvalidError
	switch {
	case errors.Is(err, service.ErrKongFPBankSource):
		response.BadRequest(c, err.Error())
	case errors.Is(err, service.ErrKongFPBankNotConfigured), errors.Is(err, service.ErrKongFPBankBadConfig),
		errors.Is(err, service.ErrKongFPBankNoPrev):
		response.Error(c, http.StatusConflict, err.Error())
	case errors.As(err, &invalid):
		response.Error(c, http.StatusUnprocessableEntity, err.Error())
	case err != nil:
		response.Error(c, http.StatusInternalServerError, err.Error())
	default:
		response.Success(c, res)
	}
}

// MonitorStatus 返回指纹巡测的状态（设计见 DESIGN-openai-fingerprint-monitor.md §5），连同指纹库一块（巡测没开时照样有）。
// 两者绑定同一时刻的现行库快照，避免并发换库导致段状态与 library 块跨库混发。
// GET /api/v1/admin/kong/fingerprint/monitor
func (h *KongFingerprintHandler) MonitorStatus(c *gin.Context) {
	var st service.KongFPMStatus
	var libStatus *service.KongFPBankStatus
	if h == nil || h.monitor == nil {
		if h != nil && h.tester != nil {
			_, lib := h.tester.Banks().Snapshot()
			libStatus = &lib
		}
		st = service.KongFPMStatus{GeneratedAt: time.Now().UTC(), Accounts: []service.KongFPMAccountStatus{},
			Recent: []service.KongFPMEvent{}}
	} else if h.tester == nil {
		st = h.monitor.StatusForBank(nil)
	} else {
		aligned := false
		for attempt := 0; attempt < 3; attempt++ {
			bank, lib := h.tester.Banks().Snapshot()
			cand, ok := h.monitor.StatusForBankWithSeq(bank, lib.BaselineSeq)
			if ok {
				st = cand
				libCopy := lib
				libStatus = &libCopy
				aligned = true
				break
			}
		}
		if !aligned {
			response.Error(c, http.StatusServiceUnavailable, "指纹库正在切换，请重试")
			return
		}
	}
	st.Library = libStatus
	response.Success(c, st)
}

// Records 导出开始已超过 1 小时的测试，连同全部份，给离线分析用。按 (started_at, verification_id) 翻页：next 是下一页的
// after_started、after_id，为空表示取完了。limit 缺省 200，超过 1000 按 1000。
// GET /api/v1/admin/kong/fingerprint/records?origin=&account_id=&model=&after_started=&after_id=&limit=
func (h *KongFingerprintHandler) Records(c *gin.Context) {
	if h == nil || h.records == nil {
		response.Error(c, http.StatusServiceUnavailable, "测试记录不可用")
		return
	}
	queryVals, qErr := url.ParseQuery(c.Request.URL.RawQuery)
	if qErr != nil {
		response.BadRequest(c, "查询参数格式不合法")
		return
	}
	f := service.KongFPRecordFilter{Origin: queryVals.Get("origin"), Model: queryVals.Get("model"), AfterID: queryVals.Get("after_id"),
		Limit: service.KongFPRecordsDefaultLimit}
	if v := queryVals.Get("account_id"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id <= 0 {
			response.BadRequest(c, "account_id 不合法")
			return
		}
		f.AccountID = id
	}
	limitExplicit := false
	if v := queryVals.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			response.BadRequest(c, "limit 不合法")
			return
		}
		f.Limit = min(n, service.KongFPRecordsMaxLimit)
		limitExplicit = true
	}
	if idVals, hasIDs := queryVals["ids"]; hasIDs {
		seen := make(map[string]bool)
		for _, rawVal := range idVals {
			for _, raw := range strings.Split(rawVal, ",") {
				id := strings.TrimSpace(raw)
				if id == "" {
					continue
				}
				parsed, err := uuid.Parse(id)
				if err != nil {
					response.BadRequest(c, "ids 包含非法 UUID")
					return
				}
				norm := parsed.String()
				if !seen[norm] {
					seen[norm] = true
					f.IDs = append(f.IDs, norm)
				}
			}
		}
		if len(f.IDs) == 0 {
			response.BadRequest(c, "ids 不能为空")
			return
		}
		if len(f.IDs) > service.KongFPRecordsMaxLimit {
			response.BadRequest(c, fmt.Sprintf("ids 数量不能超过 %d", service.KongFPRecordsMaxLimit))
			return
		}
		if limitExplicit && f.Limit < len(f.IDs) {
			response.BadRequest(c, "按 ids 回查时 limit 不能小于去重后的 ids 数量")
			return
		}
		if !limitExplicit {
			f.Limit = len(f.IDs)
		}
	}
	if v := queryVals.Get("after_started"); v != "" || f.AfterID != "" {
		if len(f.IDs) > 0 {
			response.BadRequest(c, "按 ids 回查时不能同时传 after_started / after_id")
			return
		}
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil || f.AfterID == "" {
			response.BadRequest(c, "after_started（RFC3339 时刻）与 after_id 要一起给，取上一页 next 里的两个值")
			return
		}
		f.AfterStarted = t
	}
	records, err := h.records.ListFingerprintRecords(c.Request.Context(), f)
	if err != nil {
		response.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	out := gin.H{"records": records}
	if len(f.IDs) == 0 {
		if n := len(records); n > 0 && n >= f.Limit {
			last := records[n-1]
			out["next"] = gin.H{"after_started": last.StartedAt.UTC().Format(time.RFC3339Nano), "after_id": last.VerificationID}
		}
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

// MonitorEpisodes 返回起止区间与 [since, until) 相交的全部异常段（不限 3 天，含 hard_cuts、终态 subversion 与 subversion_history）。
// GET /api/v1/admin/kong/fingerprint/monitor/episodes?since=&until=
func (h *KongFingerprintHandler) MonitorEpisodes(c *gin.Context) {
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
	episodes, err := h.records.ListMonitorEpisodes(c.Request.Context(), since, until)
	if err != nil {
		response.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	response.Success(c, gin.H{"episodes": episodes})
}
