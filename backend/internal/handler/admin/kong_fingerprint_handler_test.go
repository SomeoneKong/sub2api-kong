//go:build unit

package admin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// kongFPBankVariantForTest 是内置库改了建库时间的一份（方法相同、摘要不同）；mutate 可以再改别的字段。
func kongFPBankVariantForTest(t *testing.T, builtAt string, mutate func(b map[string]any)) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "service", "kong_data", "gpt_text_bank.json"))
	require.NoError(t, err)
	var b map[string]any
	require.NoError(t, json.Unmarshal(raw, &b))
	b["built_at"] = builtAt
	if mutate != nil {
		mutate(b)
	}
	out, err := json.Marshal(b)
	require.NoError(t, err)
	return out
}

func kongFPSHA(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// kongFPHandlerFor 用目录 dir 里的 bank.json 建指纹库句柄与处理器。
func kongFPHandlerFor(t *testing.T, path string) *KongFingerprintHandler {
	t.Helper()
	t.Setenv(service.KongFingerprintBankPathEnv, path)
	banks, err := service.KongFingerprintBanksFromEnv()
	require.NoError(t, err)
	return NewKongFingerprintHandler(service.NewKongFingerprintTester(banks, nil, nil, nil))
}

func kongFPDo(t *testing.T, h *KongFingerprintHandler, method, path, body string) (int, map[string]any) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/bank/reload", h.BankReload)
	r.GET("/monitor", h.MonitorStatus)
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var out map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	return w.Code, out
}

// 换库接口：没有候选、校验不过、批准、没有上一版、来源不对各自的返回；状态接口带上指纹库一块。
func TestKongFingerprintBankReloadHandler(t *testing.T) {
	dir := t.TempDir()
	h := kongFPHandlerFor(t, filepath.Join(dir, "bank.json"))

	code, out := kongFPDo(t, h, http.MethodPost, "/bank/reload", "")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, service.KongFPBankNoCandidate, out["data"].(map[string]any)["outcome"])

	next := filepath.Join(dir, "bank.next.json")
	require.NoError(t, os.WriteFile(next, []byte("{"), 0o600))
	code, out = kongFPDo(t, h, http.MethodPost, "/bank/reload", `{"source":"candidate"}`)
	require.Equal(t, http.StatusUnprocessableEntity, code)
	require.Contains(t, out["message"], "解析指纹库")

	require.NoError(t, os.WriteFile(next, kongFPBankVariantForTest(t, "B", nil), 0o600))
	code, out = kongFPDo(t, h, http.MethodPost, "/bank/reload", "")
	require.Equal(t, http.StatusOK, code)
	data := out["data"].(map[string]any)
	require.Equal(t, service.KongFPBankApproved, data["outcome"])
	after := data["after"].(map[string]any)
	require.Equal(t, "B", after["built_at"])
	consumers := data["consumers"].(map[string]any)
	require.Equal(t, service.KongFPConsumerDisabled, consumers["monitor"].(map[string]any)["state"])

	// 换下的是内置库，没有上一版可回滚。
	code, _ = kongFPDo(t, h, http.MethodPost, "/bank/reload", `{"source":"prev"}`)
	require.Equal(t, http.StatusConflict, code)

	code, out = kongFPDo(t, h, http.MethodGet, "/monitor", "")
	require.Equal(t, http.StatusOK, code)
	data = out["data"].(map[string]any)
	require.Equal(t, false, data["enabled"])
	library := data["library"].(map[string]any)
	require.Equal(t, after["digest"], library["current"].(map[string]any)["digest"])
	last := library["last_reload"].(map[string]any)
	require.Equal(t, "prev", last["source"], "最近一次换库是没换成的回滚")
	require.Contains(t, last["error"], "没有上一版")
	require.Equal(t, service.KongFPConsumerDisabled, library["consumers"].(map[string]any)["guard"].(map[string]any)["state"])
}

// 有请求体时 source 必须是三个值之一：写错字段名、大小写不同、重复键、显式空值、类型不对、多余内容都返回 400，现行库与
// 三个文件都不动；省略请求体才是批准候选。
func TestKongFingerprintBankReloadStrictBody(t *testing.T) {
	dir := t.TempDir()
	a, p, b := kongFPBankVariantForTest(t, "A", nil), kongFPBankVariantForTest(t, "P", nil), kongFPBankVariantForTest(t, "B", nil)
	files := map[string][]byte{"bank.json": a, "bank.prev.json": p, "bank.next.json": b}
	for name, data := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), data, 0o600))
	}
	h := kongFPHandlerFor(t, filepath.Join(dir, "bank.json"))
	for _, body := range []string{`{"soruce":"prev"}`, `{"source":null}`, `{"source":""}`, `{"source":1}`, `{"source":"prev","x":1}`,
		`{"source":"prev"} {}`, `null`, `[]`, `{"source":"other"}`, `"prev"`, `{"SOURCE":"prev"}`, `{"Source":"prev"}`,
		`{"source":"prev","SOURCE":"candidate"}`, `{"SOURCE":"candidate","source":"prev"}`, `{"source":"prev","source":"candidate"}`,
		`{"source":"candidate","source":"prev"}`, `{}`, `{"source":"prev"`} {
		code, out := kongFPDo(t, h, http.MethodPost, "/bank/reload", body)
		require.Equal(t, http.StatusBadRequest, code, body)
		require.NotEmpty(t, out["message"], body)
		for name, data := range files {
			got, err := os.ReadFile(filepath.Join(dir, name))
			require.NoError(t, err)
			require.Equal(t, kongFPSHA(data), kongFPSHA(got), "%s 之后 %s 变了", body, name)
		}
		require.Equal(t, kongFPSHA(a), h.tester.Banks().Current().Digest(), body)
	}
	code, out := kongFPDo(t, h, http.MethodPost, "/bank/reload", " \n")
	require.Equal(t, http.StatusOK, code, "只有空白等于省略")
	require.Equal(t, kongFPSHA(b), out["data"].(map[string]any)["after"].(map[string]any)["digest"])
}

// KONG_FINGERPRINT_BANK 的文件名不是 bank.json：只用内置库，候选与回滚返回原因，回到内置是未变化。
func TestKongFingerprintBankReloadBadPath(t *testing.T) {
	dir := t.TempDir()
	h := kongFPHandlerFor(t, filepath.Join(dir, "bank.prev.json"))
	code, out := kongFPDo(t, h, http.MethodPost, "/bank/reload", "")
	require.Equal(t, http.StatusConflict, code)
	require.Contains(t, out["message"], "bank.json")
	code, _ = kongFPDo(t, h, http.MethodPost, "/bank/reload", `{"source":"prev"}`)
	require.Equal(t, http.StatusConflict, code)
	code, out = kongFPDo(t, h, http.MethodPost, "/bank/reload", `{"source":"embedded"}`)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, service.KongFPBankUnchanged, out["data"].(map[string]any)["outcome"])
	_, out = kongFPDo(t, h, http.MethodGet, "/monitor", "")
	require.Contains(t, out["data"].(map[string]any)["library"].(map[string]any)["startup_error"], "bank.json")
}

// 超过 16 MiB 的候选是库本身无效：422，文件与现行库都不变。
func TestKongFingerprintBankReloadTooLarge(t *testing.T) {
	dir := t.TempDir()
	a := kongFPBankVariantForTest(t, "A", nil)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bank.json"), a, 0o600))
	h := kongFPHandlerFor(t, filepath.Join(dir, "bank.json"))
	next := filepath.Join(dir, "bank.next.json")
	require.NoError(t, os.WriteFile(next, bytes.Repeat([]byte(" "), 16<<20+1), 0o600))
	code, out := kongFPDo(t, h, http.MethodPost, "/bank/reload", "")
	require.Equal(t, http.StatusUnprocessableEntity, code)
	require.Contains(t, out["message"], "MiB")
	require.Equal(t, kongFPSHA(a), h.tester.Banks().Current().Digest())
	got, err := os.ReadFile(filepath.Join(dir, "bank.json"))
	require.NoError(t, err)
	require.Equal(t, kongFPSHA(a), kongFPSHA(got))
	_, err = os.Stat(next)
	require.NoError(t, err, "候选留在原处")
}

func TestKongFingerprintBankReloadHandlerUnavailable(t *testing.T) {
	h := NewKongFingerprintHandler(nil)
	code, _ := kongFPDo(t, h, http.MethodPost, "/bank/reload", "")
	require.Equal(t, http.StatusServiceUnavailable, code)
	code, out := kongFPDo(t, h, http.MethodGet, "/monitor", "")
	require.Equal(t, http.StatusOK, code)
	require.Nil(t, out["data"].(map[string]any)["library"], "指纹测试不可用时没有指纹库一块")
}

// 哨兵状态接口只读持有记录与事件，这两个替身只实现用到的方法。
type kongGuardStubStore struct {
	service.KongDowngradeGuardStore
}

func (kongGuardStubStore) ListEvents(context.Context, int64, int) ([]service.KongGuardEvent, error) {
	return []service.KongGuardEvent{}, nil
}

type kongGuardStubAccounts struct{ service.KongGuardAccountSource }

func (kongGuardStubAccounts) ListByPlatform(context.Context, string) ([]service.Account, error) {
	return nil, nil
}

// 哨兵 GET 的 state 是字符串：现行库能测探测模型时 running；测不了时 waiting 并带 state_reason，人工探测 503 写明原因。
func TestKongDowngradeGuardStateFollowsBank(t *testing.T) {
	dir := t.TempDir()
	fh := kongFPHandlerFor(t, filepath.Join(dir, "bank.json"))
	guard, err := service.NewKongDowngradeGuard(service.KongDowngradeGuardConfig{Mode: service.KongGuardModeObserve,
		FreshAge: 3000 * time.Second, ProbeModel: "gpt-6.2-astra", TicketHoldMax: 2},
		kongGuardStubStore{}, kongGuardStubAccounts{}, nil, fh.tester, nil)
	require.NoError(t, err)
	h := NewKongDowngradeGuardHandler(guard)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/guard", h.Status)
	r.POST("/accounts/:id/probe", h.Probe)
	do := func(method, path string) (int, map[string]any) {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		var out map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		return w.Code, out
	}

	code, out := do(http.MethodGet, "/guard")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "running", out["data"].(map[string]any)["state"])
	require.Nil(t, out["data"].(map[string]any)["state_reason"])

	unreleased := kongFPBankVariantForTest(t, "B", func(b map[string]any) { b["unreleased"] = []any{"gpt-6.2-astra"} })
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bank.next.json"), unreleased, 0o600))
	_, err = fh.tester.Banks().Reload(service.KongFPBankSourceCandidate)
	require.NoError(t, err)
	code, out = do(http.MethodGet, "/guard")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "waiting", out["data"].(map[string]any)["state"])
	require.Contains(t, out["data"].(map[string]any)["state_reason"], "gpt-6.2-astra")
	code, out = do(http.MethodPost, "/accounts/1/probe")
	require.Equal(t, http.StatusServiceUnavailable, code)
	require.Contains(t, out["message"], "gpt-6.2-astra")
}

type kongFPRecordsStub struct {
	lastFilter service.KongFPRecordFilter
	records    []service.KongFPRecord
}

func (s *kongFPRecordsStub) ListFingerprintRecords(_ context.Context, f service.KongFPRecordFilter) ([]service.KongFPRecord, error) {
	s.lastFilter = f
	return s.records, nil
}

func (s *kongFPRecordsStub) ListMonitorSlots(context.Context, time.Time, time.Time) ([]service.KongFPMSlot, error) {
	return nil, nil
}

func (s *kongFPRecordsStub) ListMonitorEpisodes(context.Context, time.Time, time.Time) ([]service.KongFPMEpisode, error) {
	return nil, nil
}

func TestKongFingerprintRecordsIDsValidation(t *testing.T) {
	stub := &kongFPRecordsStub{
		records: []service.KongFPRecord{{VerificationID: "11111111-1111-1111-1111-111111111111"}},
	}
	h := NewKongFingerprintHandler(nil)
	h.records = stub
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/records", h.Records)
	get := func(q string) (int, map[string]any) {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/records"+q, nil))
		var out map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		return w.Code, out
	}

	// 空 ids 或纯逗号返回 400，不得退回普通分页
	for _, q := range []string{"?ids=", "?ids=,,", "?ids=%20,%20"} {
		code, _ := get(q)
		require.Equal(t, http.StatusBadRequest, code, q)
	}
	// 非法 UUID 返回 400
	code, _ := get("?ids=not-a-uuid")
	require.Equal(t, http.StatusBadRequest, code)
	// limit 小于去重后 ids 数量返回 400，防止静默截断
	code, _ = get("?ids=11111111-1111-1111-1111-111111111111,22222222-2222-2222-2222-222222222222&limit=1")
	require.Equal(t, http.StatusBadRequest, code)
	// 同时传游标与 ids 返回 400
	code, _ = get("?ids=11111111-1111-1111-1111-111111111111&after_started=2026-12-20T00:00:00Z&after_id=11111111-1111-1111-1111-111111111111")
	require.Equal(t, http.StatusBadRequest, code)

	// 大小写 UUID 规范化与去重，且不返回 next
	code, out := get("?ids=11111111-1111-1111-1111-111111111111,11111111-1111-1111-1111-111111111111,22222222-2222-2222-2222-222222222222")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, []string{"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"}, stub.lastFilter.IDs)
	require.Equal(t, 2, stub.lastFilter.Limit)
	require.Nil(t, out["data"].(map[string]any)["next"])

	// 重复 ids 键应合并去重
	code, _ = get("?ids=11111111-1111-1111-1111-111111111111&ids=22222222-2222-2222-2222-222222222222")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, []string{"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"}, stub.lastFilter.IDs)

	// 非法转义或分号查询串返回 400，不得静默退回普通分页
	for _, q := range []string{"?ids=%ZZ", "?ids=11111111-1111-1111-1111-111111111111;limit=5"} {
		code, _ = get(q)
		require.Equal(t, http.StatusBadRequest, code, q)
	}
}
