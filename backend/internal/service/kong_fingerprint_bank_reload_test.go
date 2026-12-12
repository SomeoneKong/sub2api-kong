//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 换库与未发布类：外部库目录用临时目录，库文件都从内置库改出来。

// kongFPTestBanks 是只有内置库的句柄（没设外部库）。
func kongFPTestBanks(t *testing.T) *KongFingerprintBanks {
	t.Helper()
	h, err := newKongFingerprintBanks(kongFingerprintBankJSON, "")
	require.NoError(t, err)
	return h
}

// kongFPBankVariant 是在内置库上改动后的库文件；建库时间改成 tag，每个变体的摘要都不同。
func kongFPBankVariant(t *testing.T, tag string, mutate func(b map[string]any)) []byte {
	t.Helper()
	var b map[string]any
	require.NoError(t, json.Unmarshal(kongFingerprintBankJSON, &b))
	b["built_at"] = tag
	if mutate != nil {
		mutate(b)
	}
	raw, err := json.Marshal(b)
	require.NoError(t, err)
	return raw
}

// kongFPAddModel 加一个模型（计数借 gpt-6.1-terra 的）；unreleased 为真时把它标成未发布类。
func kongFPAddModel(name string, unreleased bool) func(b map[string]any) {
	return func(b map[string]any) {
		b["models"] = append(b["models"].([]any), name)
		for _, fams := range b["counts"].(map[string]any) {
			for _, byModel := range fams.(map[string]any) {
				m := byModel.(map[string]any)
				m[name] = m["gpt-6.1-terra"]
			}
		}
		if unreleased {
			b["unreleased"] = append(kongFPAnyList(b["unreleased"]), name)
		}
	}
}

// kongFPMarkUnreleased 把库里已有的模型标成未发布类。
func kongFPMarkUnreleased(names ...string) func(b map[string]any) {
	return func(b map[string]any) {
		list := kongFPAnyList(b["unreleased"])
		for _, n := range names {
			list = append(list, n)
		}
		b["unreleased"] = list
	}
}

func kongFPAnyList(v any) []any {
	list, _ := v.([]any)
	return list
}

// kongFPParseVariant 解析一个变体。
func kongFPParseVariant(t *testing.T, raw []byte) *KongFingerprintBank {
	t.Helper()
	bank, err := kongParseFingerprintBank(raw, "test")
	require.NoError(t, err)
	return bank
}

type kongFPBankDir struct {
	t   *testing.T
	dir string
}

func newKongFPBankDir(t *testing.T) *kongFPBankDir {
	return &kongFPBankDir{t: t, dir: t.TempDir()}
}

func (d *kongFPBankDir) path(name string) string { return filepath.Join(d.dir, name) }

func (d *kongFPBankDir) write(name string, data []byte) {
	d.t.Helper()
	require.NoError(d.t, os.WriteFile(d.path(name), data, 0o600))
}

// read 是文件原文；不存在时为 nil。
func (d *kongFPBankDir) read(name string) []byte {
	d.t.Helper()
	data, err := os.ReadFile(d.path(name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(d.t, err)
	return data
}

// open 按目录里的文件建句柄（启动或重启）。
func (d *kongFPBankDir) open() *KongFingerprintBanks {
	d.t.Helper()
	h, err := newKongFingerprintBanks(kongFingerprintBankJSON, d.path("bank.json"))
	require.NoError(d.t, err)
	return h
}

func kongFPDigestOf(t *testing.T, raw []byte) string {
	t.Helper()
	return kongFPParseVariant(t, raw).Digest()
}

// ---- 启动 ----

func TestKongFPBankStartup(t *testing.T) {
	embedded := kongFPTestBanks(t)
	require.Equal(t, "embedded", embedded.Current().Info().Source)
	require.Empty(t, embedded.Status().Dir)

	d := newKongFPBankDir(t)
	h := d.open()
	require.Equal(t, embedded.Current().Digest(), h.Current().Digest(), "bank.json 不存在时用内置库")
	require.Empty(t, h.Status().StartupError)

	a := kongFPBankVariant(t, "A", nil)
	d.write("bank.json", a)
	h = d.open()
	require.Equal(t, kongFPDigestOf(t, a), h.Current().Digest())
	require.Equal(t, "file:"+d.path("bank.json"), h.Current().Info().Source)

	for name, raw := range map[string][]byte{
		"坏文件":    []byte("{"),
		"改了方法":   kongFPBankVariant(t, "B", func(b map[string]any) { b["effort"] = "medium" }),
		"缺 luna": kongFPBankVariant(t, "C", kongFPDropModel("gpt-6-luna")),
	} {
		d.write("bank.json", raw)
		h = d.open()
		require.Equal(t, embedded.Current().Digest(), h.Current().Digest(), "%s：回落内置库", name)
		require.NotEmpty(t, h.Status().StartupError, name)
	}
}

// kongFPDropModel 从库里去掉一个模型（连同各题的计数）。
func kongFPDropModel(name string) func(b map[string]any) {
	return func(b map[string]any) {
		var models []any
		for _, m := range b["models"].([]any) {
			if m != name {
				models = append(models, m)
			}
		}
		b["models"] = models
		for _, fams := range b["counts"].(map[string]any) {
			for _, byModel := range fams.(map[string]any) {
				delete(byModel.(map[string]any), name)
			}
		}
	}
}

// ---- 换库操作 ----

func TestKongFPBankReloadCandidate(t *testing.T) {
	d := newKongFPBankDir(t)
	a, b := kongFPBankVariant(t, "A", nil), kongFPBankVariant(t, "B", kongFPAddModel("sol-9901", true))
	d.write("bank.json", a)
	h := d.open()
	d.write("bank.next.json", b)

	res, err := h.Reload("")
	require.NoError(t, err)
	require.Equal(t, KongFPBankSourceCandidate, res.Source)
	require.Equal(t, KongFPBankApproved, res.Outcome)
	require.Equal(t, kongFPDigestOf(t, a), res.Before.Digest)
	require.Equal(t, kongFPDigestOf(t, b), res.After.Digest)
	require.ElementsMatch(t, []string{"sol-1201", "sol-9901"}, res.After.Unreleased)
	require.Contains(t, res.After.Models, "sol-9901")
	require.Equal(t, "file:"+d.path("bank.json"), res.After.Source)
	require.Equal(t, kongFPDigestOf(t, b), h.Current().Digest())
	require.Nil(t, d.read("bank.next.json"), "候选改名成了现行")
	require.Equal(t, b, d.read("bank.json"))
	require.Equal(t, a, d.read("bank.prev.json"), "换下的外部库成为上一版")
	require.Equal(t, KongFPConsumerDisabled, res.Consumers[KongFPConsumerMonitor].State)
	require.Equal(t, KongFPConsumerDisabled, res.Consumers[KongFPConsumerGuard].State)

	// 响应丢了重试：没有候选，返回现行版本。
	res, err = h.Reload(KongFPBankSourceCandidate)
	require.NoError(t, err)
	require.Equal(t, KongFPBankNoCandidate, res.Outcome)
	require.Equal(t, kongFPDigestOf(t, b), res.After.Digest)

	// 候选与现行库摘要相同：只删掉候选。
	d.write("bank.next.json", b)
	res, err = h.Reload(KongFPBankSourceCandidate)
	require.NoError(t, err)
	require.Equal(t, KongFPBankUnchanged, res.Outcome)
	require.Nil(t, d.read("bank.next.json"))
	require.Equal(t, a, d.read("bank.prev.json"), "上一版不动")

	st := h.Status()
	require.Equal(t, kongFPDigestOf(t, b), st.Current.Digest)
	require.Nil(t, st.Candidate)
	require.NotNil(t, st.Prev)
	require.Equal(t, kongFPDigestOf(t, a), st.Prev.Digest)
	require.Equal(t, KongFPBankUnchanged, st.LastReload.Outcome)
}

func TestKongFPBankReloadPrevAndRetry(t *testing.T) {
	d := newKongFPBankDir(t)
	a, b := kongFPBankVariant(t, "A", nil), kongFPBankVariant(t, "B", nil)
	d.write("bank.json", a)
	h := d.open()
	d.write("bank.next.json", b)
	_, err := h.Reload(KongFPBankSourceCandidate)
	require.NoError(t, err)

	res, err := h.Reload(KongFPBankSourcePrev)
	require.NoError(t, err)
	require.Equal(t, KongFPBankApproved, res.Outcome)
	require.Equal(t, kongFPDigestOf(t, a), h.Current().Digest())
	require.Equal(t, a, d.read("bank.json"))
	require.Equal(t, a, d.read("bank.prev.json"), "回滚不动上一版")

	// 重试：与现行库相同，未变化，不会把撤下的 B 换回来。
	res, err = h.Reload(KongFPBankSourcePrev)
	require.NoError(t, err)
	require.Equal(t, KongFPBankUnchanged, res.Outcome)
	require.Equal(t, kongFPDigestOf(t, a), h.Current().Digest())
	require.Equal(t, kongFPDigestOf(t, a), d.open().Current().Digest(), "重启后仍是上一版")
}

func TestKongFPBankExternalToEmbeddedAndBack(t *testing.T) {
	d := newKongFPBankDir(t)
	a := kongFPBankVariant(t, "A", nil)
	d.write("bank.json", a)
	h := d.open()
	embedded := h.embedded.Digest()

	res, err := h.Reload(KongFPBankSourceEmbedded)
	require.NoError(t, err)
	require.Equal(t, KongFPBankApproved, res.Outcome)
	require.Equal(t, embedded, h.Current().Digest())
	require.Equal(t, "embedded", h.Current().Info().Source)
	require.Nil(t, d.read("bank.json"), "回到内置库删掉现行库文件")
	require.Equal(t, a, d.read("bank.prev.json"))
	require.Equal(t, embedded, d.open().Current().Digest(), "重启后仍是内置库")

	res, err = h.Reload(KongFPBankSourceEmbedded)
	require.NoError(t, err)
	require.Equal(t, KongFPBankUnchanged, res.Outcome)

	res, err = h.Reload(KongFPBankSourcePrev)
	require.NoError(t, err)
	require.Equal(t, KongFPBankApproved, res.Outcome)
	require.Equal(t, kongFPDigestOf(t, a), h.Current().Digest())
	require.Equal(t, a, d.read("bank.json"))
}

func TestKongFPBankBrokenStartupDoesNotBecomePrev(t *testing.T) {
	d := newKongFPBankDir(t)
	older, b := kongFPBankVariant(t, "older", nil), kongFPBankVariant(t, "B", nil)
	d.write("bank.json", []byte("{"))
	d.write("bank.prev.json", older)
	h := d.open()
	require.NotEmpty(t, h.Status().StartupError)
	d.write("bank.next.json", b)
	res, err := h.Reload(KongFPBankSourceCandidate)
	require.NoError(t, err)
	require.Equal(t, KongFPBankApproved, res.Outcome)
	require.Equal(t, b, d.read("bank.json"))
	require.Equal(t, older, d.read("bank.prev.json"), "坏文件不顶掉曾经生效的上一版")
}

func TestKongFPBankNotConfigured(t *testing.T) {
	h := kongFPTestBanks(t)
	_, err := h.Reload(KongFPBankSourceCandidate)
	require.ErrorIs(t, err, ErrKongFPBankNotConfigured)
	_, err = h.Reload(KongFPBankSourcePrev)
	require.ErrorIs(t, err, ErrKongFPBankNotConfigured)
	res, err := h.Reload(KongFPBankSourceEmbedded)
	require.NoError(t, err)
	require.Equal(t, KongFPBankUnchanged, res.Outcome)
	_, err = h.Reload("other")
	require.ErrorIs(t, err, ErrKongFPBankSource)

	_, err = newKongFPBankDir(t).open().Reload(KongFPBankSourcePrev)
	require.ErrorIs(t, err, ErrKongFPBankNoPrev)
}

// ---- 中断与失败 ----

func TestKongFPBankInterruptedReload(t *testing.T) {
	a, b := kongFPBankVariant(t, "A", nil), kongFPBankVariant(t, "B", nil)
	setup := func(t *testing.T) (*kongFPBankDir, *KongFingerprintBanks) {
		d := newKongFPBankDir(t)
		d.write("bank.json", a)
		h := d.open()
		d.write("bank.next.json", b)
		return d, h
	}
	failOn := func(h *KongFingerprintBanks, target string) {
		h.rename = func(oldpath, newpath string) error {
			if newpath == target {
				return errors.New("进程在这一步之前退出")
			}
			return os.Rename(oldpath, newpath)
		}
	}

	t.Run("复制上一版之后、批准点之前", func(t *testing.T) {
		d, h := setup(t)
		failOn(h, d.path("bank.json"))
		_, err := h.Reload(KongFPBankSourceCandidate)
		require.Error(t, err)
		require.Equal(t, a, d.read("bank.prev.json"), "上一版已经写下")
		require.Equal(t, a, d.read("bank.json"))
		require.Equal(t, b, d.read("bank.next.json"), "候选还在")
		require.Equal(t, kongFPDigestOf(t, a), h.Current().Digest(), "现行库不变")
		require.Equal(t, kongFPDigestOf(t, a), d.open().Current().Digest(), "重启读到旧现行")
		require.NotEmpty(t, h.Status().LastReload.Error)
	})
	t.Run("批准点之前的步骤失败", func(t *testing.T) {
		d, h := setup(t)
		failOn(h, d.path("bank.prev.json"))
		_, err := h.Reload(KongFPBankSourceCandidate)
		require.Error(t, err)
		require.Nil(t, d.read("bank.prev.json"))
		require.Nil(t, d.read("bank.prev.json.tmp"), "临时文件清掉")
		require.Equal(t, a, d.read("bank.json"))
		require.Equal(t, b, d.read("bank.next.json"))
		require.Equal(t, kongFPDigestOf(t, a), h.Current().Digest())
		require.Equal(t, kongFPDigestOf(t, a), d.open().Current().Digest(), "重启读到旧现行")
	})
	t.Run("批准点之后", func(t *testing.T) {
		d, h := setup(t)
		_, err := h.Reload(KongFPBankSourceCandidate)
		require.NoError(t, err)
		// 批准点之后只剩换内存里的现行库，进程此时退出等于直接按目录重启。
		require.Equal(t, kongFPDigestOf(t, b), d.open().Current().Digest(), "重启读到新现行")
	})
	t.Run("回滚的批准点之前失败", func(t *testing.T) {
		d, h := setup(t)
		_, err := h.Reload(KongFPBankSourceCandidate)
		require.NoError(t, err)
		failOn(h, d.path("bank.json"))
		_, err = h.Reload(KongFPBankSourcePrev)
		require.Error(t, err)
		require.Equal(t, b, d.read("bank.json"))
		require.Nil(t, d.read("bank.json.tmp"))
		require.Equal(t, kongFPDigestOf(t, b), h.Current().Digest())
	})
}

func TestKongFPBankInvalidCandidateChangesNothing(t *testing.T) {
	d := newKongFPBankDir(t)
	a := kongFPBankVariant(t, "A", nil)
	d.write("bank.json", a)
	h := d.open()
	for name, raw := range map[string][]byte{
		"坏文件":  []byte("{"),
		"改了阈值": kongFPBankVariant(t, "B", func(b map[string]any) { b["two_level"].(map[string]any)["tau"] = 0.9 }),
	} {
		d.write("bank.next.json", raw)
		_, err := h.Reload(KongFPBankSourceCandidate)
		var invalid *KongFPBankInvalidError
		require.ErrorAs(t, err, &invalid, name)
		require.Equal(t, a, d.read("bank.json"), name)
		require.Equal(t, raw, d.read("bank.next.json"), name)
		require.Nil(t, d.read("bank.prev.json"), name)
		require.Equal(t, kongFPDigestOf(t, a), h.Current().Digest(), name)
	}
	st := h.Status()
	require.NotNil(t, st.Candidate)
	require.NotEmpty(t, st.LastReload.Error)
}

// ---- 校验 ----

func TestKongFPBankMethodCheck(t *testing.T) {
	h := kongFPTestBanks(t)
	twoLevel := func(b map[string]any) map[string]any { return b["two_level"].(map[string]any) }
	rejected := map[string]func(b map[string]any){
		"改题": func(b map[string]any) {
			ch := b["challenge"].(map[string]any)
			ch["prompt"] = ch["prompt"].(string) + " "
		},
		"改挑战标识": func(b map[string]any) { b["challenge"].(map[string]any)["id"] = "text-packed-v2" },
		"调换题的顺序": func(b map[string]any) {
			kongFPSwap(b["challenge"].(map[string]any)["sections"].([]any))
			kongFPSwap(b["tasks"].([]any))
		},
		"改强度":      func(b map[string]any) { b["effort"] = "medium" },
		"改阈值":      func(b map[string]any) { twoLevel(b)["tau"] = 0.9 },
		"改最多份数":    func(b map[string]any) { twoLevel(b)["max_rounds"] = 3 },
		"改第二层最少份数": func(b map[string]any) { twoLevel(b)["pair_min_parts"] = 1 },
		"交换难分的一对":  func(b map[string]any) { kongFPSwap(twoLevel(b)["group"].([]any)) },
		"改难分的一对":   func(b map[string]any) { twoLevel(b)["group"] = []any{"gpt-6-astra", "gpt-6-sol"} },
	}
	for name, mutate := range rejected {
		_, err := h.parseExternal(kongFPBankVariant(t, name, mutate), "test")
		require.ErrorContains(t, err, "方法不一致", name)
	}
	accepted := map[string]func(b map[string]any){
		"同方法重建": nil,
		"诊断统计与平滑参数变化": func(b map[string]any) {
			b["alpha"], b["beta"], b["betas"], b["samples"] = 0.7, 3.0, map[string]any{"1": 2.0}, map[string]any{}
			tl := twoLevel(b)
			tl["beta1"], tl["level1_min_margin"], tl["level1_errors"] = 2.0, 1.0, 3
			pair := tl["pair"].(map[string]any)
			pair["w"], pair["m"], pair["cap"], pair["epsilon"] = 1.5, 0.2, 2.0, 0.1
		},
		"计数变化": func(b map[string]any) {
			b["counts"].(map[string]any)["pk-email"].(map[string]any)["word"].(map[string]any)["gpt-6-sol"].(map[string]any)["zzz"] = 3.0
		},
		"加一个未发布类": kongFPAddModel("sol-9901", true),
	}
	for name, mutate := range accepted {
		_, err := h.parseExternal(kongFPBankVariant(t, name, mutate), "test")
		require.NoError(t, err, name)
	}
}

func kongFPSwap(list []any) { list[0], list[1] = list[1], list[0] }

func TestKongFPBankUnreleasedAndLunaValidation(t *testing.T) {
	cases := map[string]struct {
		mutate func(b map[string]any)
		want   string
	}{
		"缺 gpt-6-luna":   {kongFPDropModel("gpt-6-luna"), "luna 档"},
		"缺 gpt-5.6-luna": {kongFPDropModel("gpt-5.6-luna"), "luna 档"},
		"未发布类不在库里":       {kongFPMarkUnreleased("sol-9901"), "不是库里的模型"},
		"未发布类重复": {func(b map[string]any) {
			kongFPAddModel("sol-9901", true)(b)
			kongFPMarkUnreleased("sol-9901")(b)
		}, "重复"},
		"未发布类在难分的一对里":  {kongFPMarkUnreleased("gpt-6.1-sol"), "难分的一对"},
		"未发布类是 luna 档": {kongFPMarkUnreleased("gpt-6-luna"), "luna 档"},
	}
	for name, c := range cases {
		_, err := kongParseFingerprintBank(kongFPBankVariant(t, name, c.mutate), "test")
		require.ErrorContains(t, err, c.want, name)
	}
	bank := kongFPParseVariant(t, kongFPBankVariant(t, "ok", kongFPAddModel("sol-9901", true)))
	require.True(t, bank.HasModel("sol-9901"))
	require.True(t, bank.IsUnreleased("sol-9901"))
	require.False(t, bank.CanTarget("sol-9901"))
	require.True(t, bank.CanTarget("gpt-6.2-sol"))
	require.ElementsMatch(t, []string{"sol-1201", "sol-9901"}, bank.Version()["unreleased"])
	none := kongFPParseVariant(t, kongFPBankVariant(t, "none", func(b map[string]any) {
		kongFPDropModel("sol-1201")(b)
		delete(b, "unreleased")
	}))
	require.Empty(t, none.Unreleased(), "字段缺失等于空列表")
	raw, err := json.Marshal(none.Version())
	require.NoError(t, err)
	require.Contains(t, string(raw), `"unreleased":[]`)
}

// ---- 巡测与哨兵：不随换库启停，在动作点按现行库判断 ----

func TestKongFPBankConsumerStatus(t *testing.T) {
	d := newKongFPBankDir(t)
	h := d.open()
	st := h.Status().Consumers
	require.Equal(t, KongFPConsumerDisabled, st[KongFPConsumerMonitor].State, "没启动的是未启用")
	require.Equal(t, KongFPConsumerDisabled, st[KongFPConsumerGuard].State)
	h.attach(KongFPConsumerMonitor, KongFingerprintMonitorConfig{Models: []string{"gpt-6.2-sol", "gpt-6.2-astra"}}.validate)
	h.attach(KongFPConsumerGuard, func(b *KongFingerprintBank) error { return kongGuardProbeModelCheck(b, "gpt-6.2-astra") })
	st = h.Status().Consumers
	require.Equal(t, KongFPConsumerRunning, st[KongFPConsumerMonitor].State)
	require.Equal(t, KongFPConsumerRunning, st[KongFPConsumerGuard].State)

	d.write("bank.next.json", kongFPBankVariant(t, "B", kongFPMarkUnreleased("gpt-6.2-sol", "gpt-6.2-astra")))
	res, err := h.Reload(KongFPBankSourceCandidate)
	require.NoError(t, err)
	require.Equal(t, KongFPBankApproved, res.Outcome, "不兼容的库照样换")
	mon, guard := res.Consumers[KongFPConsumerMonitor], res.Consumers[KongFPConsumerGuard]
	require.Equal(t, KongFPConsumerWaiting, mon.State)
	require.Contains(t, mon.Reason, "gpt-6.2-sol")
	require.Contains(t, mon.Reason, "gpt-6.2-astra", "列出每个测不了的目标")
	require.Equal(t, KongFPConsumerWaiting, guard.State)
	require.Contains(t, guard.Reason, "探测模型 gpt-6.2-astra")

	res, err = h.Reload(KongFPBankSourceEmbedded)
	require.NoError(t, err)
	require.Equal(t, KongFPConsumerRunning, res.Consumers[KongFPConsumerMonitor].State)
	require.Equal(t, KongFPConsumerRunning, res.Consumers[KongFPConsumerGuard].State)
}

// 真的巡测与哨兵：换上不兼容的库后同一个实例照常运行，状态里是等待兼容库，巡测的配置照常可见，哨兵拒绝人工探测；
// 换回兼容库后是运行中。
func TestKongFPConsumersKeepRunningAcrossReload(t *testing.T) {
	d := newKongFPBankDir(t)
	h := d.open()
	tester := NewKongFingerprintTester(h, kongFPFakeAccounts{}, &kongFPFakeUpstream{}, &kongFPFakeStore{})
	cfg := KongFingerprintMonitorConfig{Enabled: true, Models: []string{"gpt-6.2-sol", "gpt-6.2-astra"}, Interval: 8 * time.Hour, Novelty: 0.12}
	monitor, err := NewKongFingerprintMonitor(cfg, tester, &kongFPMFakeAccounts{byID: map[int64]*Account{}},
		&kongFPMFakeQuota{usage: func(*Account) (*OpenAIQuotaUsage, error) { return nil, errors.New("不读") }}, &kongFPMFakeStore{})
	require.NoError(t, err)
	gstore := newKongGuardFakeStore()
	guard, err := NewKongDowngradeGuard(KongDowngradeGuardConfig{Mode: KongGuardModeObserve, FreshAge: 3000 * time.Second,
		ProbeBusy: 10 * time.Minute, ProbeIdle: time.Hour, ProbeModel: "gpt-6.2-astra", TicketHoldMax: 2},
		gstore, gstore, &kongGuardFakeProber{}, tester, nil)
	require.NoError(t, err)
	monitor.Start()
	t.Cleanup(StopKongFingerprintMonitor)
	guard.Start()
	t.Cleanup(guard.Stop)
	state := func(name string) string { return h.Status().Consumers[name].State }
	require.Equal(t, KongFPConsumerRunning, state(KongFPConsumerMonitor))
	require.Equal(t, KongFPConsumerRunning, state(KongFPConsumerGuard))
	require.Eventually(t, func() bool { return monitor.Status().Ready }, 5*time.Second, 10*time.Millisecond)

	d.write("bank.next.json", kongFPBankVariant(t, "B", kongFPMarkUnreleased("gpt-6.2-sol", "gpt-6.2-astra")))
	_, err = h.Reload(KongFPBankSourceCandidate)
	require.NoError(t, err)
	require.Equal(t, KongFPConsumerWaiting, state(KongFPConsumerMonitor))
	require.Equal(t, KongFPConsumerWaiting, state(KongFPConsumerGuard))
	require.Equal(t, KongFPConsumerWaiting, guard.BankState().State)
	st := monitor.Status()
	require.True(t, st.Enabled)
	require.True(t, st.Ready, "实例没有停")
	require.Equal(t, cfg.Models, st.Models)
	require.Equal(t, 8.0, st.IntervalHours)
	require.Equal(t, 0.12, st.NoveltyThreshold)
	_, err = guard.ManualProbe(context.Background(), 1)
	require.ErrorIs(t, err, ErrKongGuardBankUnavailable)
	require.ErrorContains(t, err, "gpt-6.2-astra")

	_, err = h.Reload(KongFPBankSourceEmbedded)
	require.NoError(t, err)
	require.Equal(t, KongFPConsumerRunning, state(KongFPConsumerMonitor))
	require.Equal(t, KongFPConsumerRunning, state(KongFPConsumerGuard))
	_, err = guard.ManualProbe(context.Background(), 1)
	require.NotErrorIs(t, err, ErrKongGuardBankUnavailable, "换回兼容库后人工探测照常受理（这里账号不存在）")
}

// 换到测不了目标的库：在途的巡测测试照常收尾、按开测时的库归类；之后这个目标的时隙按"库里没有这个模型"跳过，不读额度、
// 不发挑战；换回兼容库后照常测。
func TestKongFPMSkipsTargetNotInBank(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	d := newKongFPBankDir(t)
	h.m.banks = d.open()
	d.write("bank.next.json", kongFPBankVariant(t, "B", kongFPMarkUnreleased("gpt-6.2-sol")))
	h.tester.onExecute = func(r *kongFPMFakeRun) {
		if r.model == "gpt-6.2-sol" && h.m.banks.Current().CanTarget("gpt-6.2-sol") {
			_, err := h.m.banks.Reload(KongFPBankSourceCandidate) // 测试进行中换库
			require.NoError(t, err)
		}
	}
	solRuns := func() int {
		n := 0
		for _, r := range h.tester.runs {
			if r.model == "gpt-6.2-sol" {
				n++
			}
		}
		return n
	}
	h.start()
	first := h.pair(1, "gpt-6.2-sol").SlotID
	h.m.slots[h.pair(1, "gpt-6.2-astra").SlotID].DueAt = kongFPMT0.Add(3*time.Hour + 10*time.Minute)
	h.step(kongFPMT0.Add(3 * time.Hour))
	require.Equal(t, 1, solRuns())
	h.flush()
	ended := h.endedSlots()[first]
	require.Equal(t, "tested", ended.Outcome, "在途的测试照常收尾")
	require.Equal(t, KongFPMCategoryNormal, ended.Category)

	h.step(kongFPMT0.Add(3*time.Hour + 10*time.Minute))
	require.Len(t, h.tester.runs, 2, "astra 不受影响")
	reads := h.quota.calls[1]
	h.step(kongFPMT0.Add(9 * time.Hour)) // sol 的下一个时隙
	require.Equal(t, 1, solRuns(), "测不了的目标不发挑战")
	require.Equal(t, KongFPMSkipNotInBank, h.skip(1, "gpt-6.2-sol"))
	require.Equal(t, reads, h.quota.calls[1], "不读额度")
	require.Equal(t, kongFPMT0.Add(10*time.Hour), h.m.slots[h.pair(1, "gpt-6.2-sol").SlotID].DueAt, "照其他跳过原因 1 小时后再看")
	require.Equal(t, 1, h.m.Status().Coverage.Skipping[KongFPMSkipNotInBank])

	_, err := h.m.banks.Reload(KongFPBankSourceEmbedded)
	require.NoError(t, err)
	h.step(kongFPMT0.Add(10 * time.Hour))
	require.Equal(t, 2, solRuns(), "换回兼容库后照常测")
}

// 哨兵在现行库测不了探测模型时：人工探测返回不可用，主动探测拒绝也不凭票关闭（记下检测任务），已有持有记录的确认不派发；
// 换回兼容库后检测与确认照常进行。
func TestKongGuardBankUnavailable(t *testing.T) {
	h := newKongGuardHarness(t, KongGuardModeOn)
	h.g.cfg.ProbeModel = "gpt-6.2-astra"
	d := newKongFPBankDir(t)
	h.g.banks = d.open()
	for id := int64(1); id <= 3; id++ {
		h.store.addAccount(id, true)
	}
	h.store.accounts[3].acc.Schedulable = false
	h.store.accounts[3].acc.Extra["kong_downgrade_guard_hold"] = map[string]any{"op": "op-held", "stage": KongGuardStageSuspect}
	h.g.restored = true
	h.g.refreshSnapshot()
	h.g.lastMaint = h.now
	h.g.acct(2).lastOutput = h.now
	for _, id := range []int64{1, 2} {
		h.g.acct(id).lastVerdict, h.g.acct(id).lastProbe = h.now, h.now
	}
	h.probe.refuse[1] = true

	d.write("bank.next.json", kongFPBankVariant(t, "B", kongFPMarkUnreleased("gpt-6.2-astra")))
	_, err := h.g.banks.Reload(KongFPBankSourceCandidate)
	require.NoError(t, err)
	require.Equal(t, KongFPConsumerWaiting, h.g.BankState().State)

	_, err = h.g.ManualProbe(context.Background(), 1)
	require.ErrorIs(t, err, ErrKongGuardBankUnavailable)
	require.Zero(t, h.probe.calls, "人工探测不发请求")

	h.g.decideHold(1, 0, h.now)
	require.Nil(t, h.store.hold(1), "不凭票关闭")
	require.True(t, h.store.schedulable(1))
	var reasons []any
	for _, ev := range h.store.eventsOf(KongGuardEventHoldSkipped) {
		reasons = append(reasons, ev.Detail["reason"])
	}
	require.Contains(t, reasons, "fingerprint_bank")
	require.Len(t, h.g.detects, 1, "记下检测任务，换上兼容的库后再测")

	h.now = h.now.Add(30 * time.Second)
	h.tick()
	require.Empty(t, h.fp.runs, "检测与确认都不派发")
	require.Len(t, h.g.detects, 1)

	_, err = h.g.banks.Reload(KongFPBankSourceEmbedded)
	require.NoError(t, err)
	h.fp.decided[1] = "gpt-5.6-luna"
	h.now = h.now.Add(30 * time.Second)
	h.tick()
	require.ElementsMatch(t, []int64{1, 3}, h.fp.runs, "检测与确认恢复")
	if hold := h.store.hold(1); hold == nil || hold.Stage != KongGuardStageConfirmed {
		t.Fatalf("检测确认 luna 后应关闭: %+v", hold)
	}
}

func TestKongFPBankPathMustBeBankJSON(t *testing.T) {
	d := newKongFPBankDir(t)
	a := kongFPBankVariant(t, "A", nil)
	d.write("bank.next.json", a)
	h, err := newKongFingerprintBanks(kongFingerprintBankJSON, d.path("bank.next.json"))
	require.NoError(t, err)
	require.Equal(t, "embedded", h.Current().Info().Source, "配置错误时只用内置库")
	st := h.Status()
	require.Contains(t, st.StartupError, "bank.json")
	require.Empty(t, st.Dir)
	for _, source := range []string{KongFPBankSourceCandidate, KongFPBankSourcePrev} {
		_, err = h.Reload(source)
		require.ErrorIs(t, err, ErrKongFPBankBadConfig, source)
	}
	res, err := h.Reload(KongFPBankSourceEmbedded)
	require.NoError(t, err)
	require.Equal(t, KongFPBankUnchanged, res.Outcome)
	require.Equal(t, a, d.read("bank.next.json"), "不碰目录")
}

func TestKongFPBankTooLargeIsInvalid(t *testing.T) {
	d := newKongFPBankDir(t)
	a := kongFPBankVariant(t, "A", nil)
	d.write("bank.json", a)
	h := d.open()
	big := bytes.Repeat([]byte(" "), kongFPBankMaxBytes+1)
	d.write("bank.next.json", big)
	_, err := h.Reload(KongFPBankSourceCandidate)
	var invalid *KongFPBankInvalidError
	require.ErrorAs(t, err, &invalid)
	require.ErrorContains(t, err, "MiB")
	require.Equal(t, a, d.read("bank.json"))
	require.Equal(t, kongFPDigestOf(t, a), h.Current().Digest())
	d.write("bank.prev.json", big)
	_, err = h.Reload(KongFPBankSourcePrev)
	require.ErrorAs(t, err, &invalid)
}

// ---- 一次测试只用一份库 ----

func TestKongFingerprintRunKeepsBankSnapshot(t *testing.T) {
	up := &kongFPFakeUpstream{steps: []kongFPStep{kongFPAnswer(t, "gpt-6-sol#0", "")}}
	store := &kongFPFakeStore{}
	tester := newKongFPTestTester(t, up, store, kongFPFakeAccounts{1: kongFPOAuthAccount(1, nil)})
	old := tester.banks.Current()
	// 新库把目标标成未发布类：之后开始的测试不能再以它为目标。
	next := kongFPParseVariant(t, kongFPBankVariant(t, "new", kongFPMarkUnreleased(kongFPTestTarget)))
	run, err := tester.Begin(context.Background(), 1, kongFPTestTarget)
	require.NoError(t, err)
	var result *KongFingerprintTestResult
	run.Execute(context.Background(), func(e KongFingerprintTestEvent) {
		if e.Type == "started" {
			tester.banks.cur.Store(next) // 测试进行中换库
		}
		if e.Type == "done" {
			result = e.Result
		}
	})
	kongFPCheckResult(t, result, KongFingerprintExecCompleted, kongFingerprintEndConfident, KongFingerprintVerdictMatch, 1)
	require.Same(t, old, run.Bank())
	require.Equal(t, old.Digest(), store.probes[0].LibraryVersion["digest"], "记录里是开测时的库")

	_, err = tester.Begin(context.Background(), 1, kongFPTestTarget)
	require.ErrorIs(t, err, ErrKongFingerprintTarget, "之后开始的测试用新库")
	for _, target := range tester.Targets() {
		require.NotEqual(t, kongFPTestTarget, target.Model, "可选目标用现行库，不列未发布类")
	}
}

// ---- 未发布类 ----

func TestKongFingerprintUnreleasedNotTarget(t *testing.T) {
	tester := newKongFPTestTester(t, &kongFPFakeUpstream{}, &kongFPFakeStore{}, kongFPFakeAccounts{1: kongFPOAuthAccount(1, nil)})
	tester.banks.cur.Store(kongFPParseVariant(t, kongFPBankVariant(t, "u", kongFPAddModel("sol-9901", true))))
	_, err := tester.Begin(context.Background(), 1, "sol-9901")
	require.ErrorIs(t, err, ErrKongFingerprintTarget)
	targets := tester.Targets()
	require.Len(t, targets, 11)
	for _, target := range targets {
		require.False(t, tester.banks.Current().IsUnreleased(target.Model), target.Model)
	}
	cfg := KongFingerprintMonitorConfig{Models: []string{"gpt-6.2-sol"}}
	require.NoError(t, cfg.validate(tester.banks.Current()))
	require.ErrorContains(t, KongFingerprintMonitorConfig{Models: []string{"sol-9901"}}.validate(tester.banks.Current()), "未发布类")
	require.ErrorContains(t, KongFingerprintMonitorConfig{Models: []string{"gpt-6.3-sol"}}.validate(tester.banks.Current()), "库里没有")
}

func TestKongFPMClassifyUnreleased(t *testing.T) {
	bank := kongFPParseVariant(t, kongFPBankVariant(t, "u", kongFPAddModel("sol-9901", true)))
	valid := KongFingerprintRunPart{Valid: true, Novelty: kongFPMPtr(0.02)}
	facts := KongFPMTestFacts{Target: "gpt-6.2-sol", Execution: KongFingerprintExecCompleted, Verdict: KongFingerprintVerdictMismatch,
		FingerprintDecided: "sol-9901", Parts: []KongFingerprintRunPart{valid}, Threshold: 0.10,
		Unreleased: bank.Unreleased(), LibraryDigest: bank.Digest()}
	ev := kongFPMClassify(bank, facts)
	require.Equal(t, KongFPMCategorySuspectNew, ev.Category)
	require.Empty(t, ev.SwitchedTo)
	require.Contains(t, ev.Signals, "fingerprint:sol-9901")
	require.Empty(t, ev.Note, "当场归类用的就是这次测试的库")

	// 旧记录没有名单，按空名单：同一个结论落到"疑似换成"。
	old := facts
	old.Unreleased = nil
	ev = kongFPMClassify(bank, old)
	require.Equal(t, KongFPMCategorySuspectSwitch, ev.Category)
	require.Equal(t, "sol-9901", ev.SwitchedTo)

	// luna 仍在未发布类之前。
	luna := facts
	luna.FingerprintDecided = "gpt-6-luna"
	require.Equal(t, KongFPMCategoryDowngrade, kongFPMClassify(bank, luna).Category)

	// 回报名对库里的模型时跳过未发布类。
	reported := facts
	reported.FingerprintDecided, reported.Parts = "", []KongFingerprintRunPart{{ReportedModel: "sol-9901"}}
	require.Equal(t, KongFPMCategorySuspectNew, kongFPMClassify(bank, reported).Category)
	released := kongFPParseVariant(t, kongFPBankVariant(t, "r", kongFPAddModel("sol-9901", false)))
	reported.LibraryDigest = released.Digest()
	ev = kongFPMClassify(released, reported)
	require.Equal(t, KongFPMCategorySuspectSwitch, ev.Category)
	require.Equal(t, "sol-9901", ev.SwitchedTo)
}

func TestKongFPMLiveUsesTestBank(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	h.tester.bank = kongFPParseVariant(t, kongFPBankVariant(t, "u", kongFPAddModel("sol-9901", true)))
	h.answer[kongFPMKey{1, "gpt-6.2-sol"}] = func() KongFingerprintRunSummary {
		return KongFingerprintRunSummary{
			Result: &KongFingerprintTestResult{Execution: KongFingerprintExecCompleted, Verdict: KongFingerprintVerdictMismatch,
				EndReason: kongFingerprintEndConfident, Decided: "sol-9901"},
			FingerprintDecided: "sol-9901",
			Parts:              []KongFingerprintRunPart{{ReportedModel: "gpt-6.2-sol", Valid: true, Novelty: kongFPMPtr(0.02)}},
		}
	}
	h.start()
	h.step(kongFPMT0.Add(3 * time.Hour))
	e := h.episode(1, "gpt-6.2-sol")
	require.NotNil(t, e)
	require.Equal(t, KongFPMCategorySuspectNew, e.LastAnomaly.Category)
	require.Contains(t, e.LastAnomaly.Signals, "fingerprint:sol-9901")
	for _, r := range h.tester.runs {
		lib := r.context["library"].(map[string]any)
		require.Equal(t, h.tester.bank.Digest(), lib["digest"], "context.library 是这次测试的库")
		require.ElementsMatch(t, []string{"sol-1201", "sol-9901"}, lib["unreleased"])
	}
}

func TestKongFPMRecoverUsesRecordedUnreleased(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, false), kongFPMAccount(2, false))
	current := h.m.banks.Current().Digest()
	pair := func(id int64, slot string) KongFPMPair {
		return KongFPMPair{AccountID: id, Model: "gpt-6.2-sol", IncludedAt: kongFPMT0, SlotID: slot}
	}
	slot := func(id int64, slot, test string) KongFPMSlot {
		return KongFPMSlot{ID: slot, AccountID: id, Model: "gpt-6.2-sol", PlannedAt: kongFPMT0, DueAt: kongFPMT0, VerificationID: test}
	}
	h.store.loaded = KongFPMLoaded{Pairs: []KongFPMPair{pair(1, "slot-1"), pair(2, "slot-2")},
		Slots: []KongFPMSlot{slot(1, "slot-1", "t-new"), slot(2, "slot-2", "t-old")}}
	facts := func(test string) KongFPMTestFacts {
		return KongFPMTestFacts{TestID: test, StartedAt: kongFPMT0, Target: "gpt-6.2-sol", Execution: KongFingerprintExecCompleted,
			Verdict: KongFingerprintVerdictMismatch, FingerprintDecided: "sol-9901", Threshold: 0.10,
			Parts: []KongFingerprintRunPart{{Valid: true, Novelty: kongFPMPtr(0.02)}}}
	}
	// t-new 用的是带 sol-9901 的外部库（现行已换回内置库）；t-old 是升级前的记录，没有名单。
	recorded := facts("t-new")
	recorded.Unreleased, recorded.LibraryDigest = []string{"sol-9901"}, "digest-of-v6"
	legacy := facts("t-old")
	legacy.LibraryDigest = current
	h.store.pending = []KongFPMStoredTest{{AccountID: 1, Kinds: []string{"base"}, Facts: recorded},
		{AccountID: 2, Kinds: []string{"base"}, Facts: legacy}}
	h.clock.advance(time.Hour)
	require.True(t, h.m.recover())
	got := map[string]KongFPMEvidence{}
	for _, b := range h.store.batches {
		for id, ev := range b.Classifications {
			got[id] = ev
		}
	}
	require.Equal(t, KongFPMCategorySuspectNew, got["t-new"].Category, "按记录里的未发布名单")
	require.Equal(t, "按现行库补归类", got["t-new"].Note)
	require.Equal(t, KongFPMCategorySuspectSwitch, got["t-old"].Category, "旧记录按空名单")
	require.Empty(t, got["t-old"].Note)
}

func TestKongGuardClassifyUnreleased(t *testing.T) {
	done := func(decided string) *KongFingerprintTestResult {
		return &KongFingerprintTestResult{Execution: KongFingerprintExecCompleted, Decided: decided, Verdict: KongFingerprintVerdictMismatch}
	}
	withSol := kongFPParseVariant(t, kongFPBankVariant(t, "u", kongFPAddModel("sol-9901", true)))
	require.Equal(t, kongGuardFPInconclusive, kongGuardClassify(done("sol-9901"), "gpt-6.2-astra", withSol))
	require.Equal(t, kongGuardFPLuna, kongGuardClassify(done("gpt-6-luna"), "gpt-6.2-astra", withSol))
	require.Equal(t, kongGuardFPNormal, kongGuardClassify(done("gpt-6.2-sol"), "gpt-6.2-astra", withSol))
	// 可作探测模型的模型若在这次测试的库里是未发布类，也记未确认。
	marked := kongFPParseVariant(t, kongFPBankVariant(t, "m", kongFPMarkUnreleased("gpt-6.2-sol")))
	require.Equal(t, kongGuardFPInconclusive, kongGuardClassify(done("gpt-6.2-sol"), "gpt-6.2-astra", marked))

	// 哨兵的确认任务拿到未发布类：未确认，保持关闭、之后重测。
	h := newKongGuardHarness(t, KongGuardModeOn)
	h.fp.bank = withSol
	h.fp.decided[1] = "sol-9901"
	verdict, _, _ := h.g.fingerprint(kongGuardJob{accountID: 1, fp: true, purpose: kongGuardPurposeConfirm})
	require.Equal(t, kongGuardFPInconclusive, verdict)

	// 写进事件的哨兵分类单独记在 guard_verdict，不被测试器结论的 verdict 盖掉。
	h2 := newKongGuardHarness(t, KongGuardModeObserve)
	h2.fp.bank = withSol
	want := map[int64][2]string{1: {"sol-9901", kongGuardFPInconclusive}, 2: {"gpt-6-luna", kongGuardFPLuna}, 3: {"gpt-6.1-sol", kongGuardFPNormal}}
	for id, c := range want {
		h2.fp.decided[id] = c[0]
		h2.g.startDetect(id, 0, kongGuardPurposeObserve, 0, "observe")
	}
	h2.runJobs()
	events := h2.store.eventsOf(KongGuardEventFingerprint)
	require.Len(t, events, len(want))
	for _, ev := range events {
		require.Equal(t, want[ev.AccountID][1], ev.Detail["guard_verdict"], "账号 %d", ev.AccountID)
		require.Equal(t, want[ev.AccountID][0], ev.Detail["decided"])
		require.Contains(t, ev.Detail, "verdict", "测试器的结论照旧在 verdict")
	}
}

// kongFPGateAccounts 的 GetByID 可以被拦住：读账号时先报到，等放行才返回。
type kongFPGateAccounts struct {
	kongFPFakeAccounts
	mu      sync.Mutex
	entered chan struct{}
	gate    chan struct{}
}

func (a *kongFPGateAccounts) block() (entered, gate chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entered, a.gate = make(chan struct{}, 1), make(chan struct{})
	return a.entered, a.gate
}

func (a *kongFPGateAccounts) unblock() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entered, a.gate = nil, nil
}

func (a *kongFPGateAccounts) GetByID(ctx context.Context, id int64) (*Account, error) {
	a.mu.Lock()
	entered, gate := a.entered, a.gate
	a.mu.Unlock()
	if gate != nil {
		entered <- struct{}{}
		<-gate
	}
	return a.kongFPFakeAccounts.GetByID(ctx, id)
}

// 旧任务占着账号时，新请求已按旧库过了快速检查、正在读账号；这时换上把目标标为未发布类的库，旧任务照常按旧库收尾、释放账号，
// 新请求占到账号后按换后的库校验目标：拒绝、不发挑战，账号随即放开。
func TestKongFingerprintBeginTakesBankAfterClaim(t *testing.T) {
	d := newKongFPBankDir(t)
	banks := d.open()
	accounts := &kongFPGateAccounts{kongFPFakeAccounts: kongFPFakeAccounts{1: kongFPOAuthAccount(1, nil)}}
	up := &kongFPFakeUpstream{steps: []kongFPStep{kongFPAnswer(t, "gpt-6-sol#0", "")}}
	tester := NewKongFingerprintTester(banks, accounts, up, &kongFPFakeStore{})
	ctx := context.Background()
	old, err := tester.Begin(ctx, 1, kongFPTestTarget)
	require.NoError(t, err)

	entered, gate := accounts.block()
	type begun struct {
		run *KongFingerprintRun
		err error
	}
	done := make(chan begun, 1)
	go func() {
		run, err := tester.Begin(ctx, 1, kongFPTestTarget)
		done <- begun{run, err}
	}()
	<-entered
	d.write("bank.next.json", kongFPBankVariant(t, "B", kongFPMarkUnreleased(kongFPTestTarget)))
	_, err = banks.Reload(KongFPBankSourceCandidate)
	require.NoError(t, err)
	var result *KongFingerprintTestResult
	old.Execute(ctx, func(e KongFingerprintTestEvent) {
		if e.Type == "done" {
			result = e.Result
		}
	})
	kongFPCheckResult(t, result, KongFingerprintExecCompleted, kongFingerprintEndConfident, KongFingerprintVerdictMatch, 1)
	close(gate)
	got := <-done
	require.ErrorIs(t, got.err, ErrKongFingerprintTarget)
	require.Nil(t, got.run)
	require.Len(t, up.challenges, 1, "新请求没发挑战")
	accounts.unblock()
	again, err := tester.Begin(ctx, 1, "gpt-6.1-sol")
	require.NoError(t, err, "账号已放开")
	again.Abort()
}

// kongGuardGateAccounts 同上，给哨兵用。
type kongGuardGateAccounts struct {
	*kongGuardFakeStore
	mu      sync.Mutex
	entered chan struct{}
	gate    chan struct{}
}

func (a *kongGuardGateAccounts) GetByID(ctx context.Context, id int64) (*Account, error) {
	a.mu.Lock()
	entered, gate := a.entered, a.gate
	a.mu.Unlock()
	if gate != nil {
		entered <- struct{}{}
		<-gate
	}
	return a.kongGuardFakeStore.GetByID(ctx, id)
}

// 人工票探测同样：读账号期间换上测不了探测模型的库，占到账号后再核一次，不发探测、放开账号、返回不可用。
func TestKongGuardManualProbeChecksBankAfterClaim(t *testing.T) {
	store := newKongGuardFakeStore()
	store.addAccount(1, true)
	accounts := &kongGuardGateAccounts{kongGuardFakeStore: store}
	probe := &kongGuardFakeProber{refuse: map[int64]bool{}, noTick: map[int64]bool{}, fail: map[int64]error{}}
	g := newKongDowngradeGuard(KongDowngradeGuardConfig{Mode: KongGuardModeOn, GroupID: 10, ProbeModel: "gpt-6.2-astra", TicketHoldMax: 2},
		store, accounts, probe, &kongGuardFakeFP{decided: map[int64]string{}}, nil)
	t.Cleanup(g.cancel)
	d := newKongFPBankDir(t)
	g.banks = d.open()

	require.True(t, g.claim(1), "旧任务占着账号")
	accounts.mu.Lock()
	accounts.entered, accounts.gate = make(chan struct{}, 1), make(chan struct{})
	entered, gate := accounts.entered, accounts.gate
	accounts.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := g.ManualProbe(context.Background(), 1)
		done <- err
	}()
	<-entered
	d.write("bank.next.json", kongFPBankVariant(t, "B", kongFPMarkUnreleased("gpt-6.2-astra")))
	_, err := g.banks.Reload(KongFPBankSourceCandidate)
	require.NoError(t, err)
	g.release(1)
	close(gate)
	require.ErrorIs(t, <-done, ErrKongGuardBankUnavailable)
	require.Zero(t, probe.calls, "没发探测")
	require.True(t, g.claim(1), "账号已放开")
}

// 状态接口在换库进行中等它做完：现行库、最近一次换库与消费者状态都按同一份库给出。
func TestKongFPBankStatusWaitsForReload(t *testing.T) {
	d := newKongFPBankDir(t)
	h := d.open()
	h.attach(KongFPConsumerMonitor, KongFingerprintMonitorConfig{Models: []string{"gpt-6.2-sol"}}.validate)
	b := kongFPBankVariant(t, "B", kongFPMarkUnreleased("gpt-6.2-sol"))
	d.write("bank.next.json", b)
	entered, release := make(chan struct{}), make(chan struct{})
	h.rename = func(oldpath, newpath string) error {
		if newpath == d.path("bank.json") {
			close(entered)
			<-release
		}
		return os.Rename(oldpath, newpath)
	}
	reloaded := make(chan error, 1)
	go func() {
		_, err := h.Reload(KongFPBankSourceCandidate)
		reloaded <- err
	}()
	<-entered
	got := make(chan KongFPBankStatus, 1)
	go func() { got <- h.Status() }()
	select {
	case <-got:
		t.Fatal("换库进行中状态不应先返回")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-reloaded)
	st := <-got
	require.Equal(t, kongFPDigestOf(t, b), st.Current.Digest)
	require.Equal(t, st.Current.Digest, st.LastReload.Digest)
	require.Equal(t, KongFPBankApproved, st.LastReload.Outcome)
	require.Contains(t, st.Current.Unreleased, "gpt-6.2-sol")
	require.Equal(t, KongFPConsumerWaiting, st.Consumers[KongFPConsumerMonitor].State)
}

// 状态接口里的目录摘要：候选与上一版都按原文算 sha256，与库版本里的摘要同口径。
func TestKongFPBankStatusFiles(t *testing.T) {
	d := newKongFPBankDir(t)
	b := kongFPBankVariant(t, "B", nil)
	d.write("bank.next.json", b)
	d.write("bank.prev.json", bytes.Repeat([]byte("x"), 10))
	st := d.open().Status()
	require.Equal(t, d.dir, st.Dir)
	require.Equal(t, kongFPDigestOf(t, b), st.Candidate.Digest)
	require.NotEmpty(t, st.Prev.Digest)
	require.Nil(t, st.LastReload)
}
