//go:build unit

package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// kongFPFamilyBankJSON 在内置库基础上复制两个额外未发布成员（sol-1217、sol-1224）并附加未发布家族 sol-gray。
func kongFPFamilyBankJSON(t *testing.T, builtAt string, bias map[string]float64, beta float64, extraFams map[string]any) []byte {
	t.Helper()
	var b map[string]any
	require.NoError(t, json.Unmarshal(kongFingerprintBankJSON, &b))
	b["built_at"] = builtAt
	models := b["models"].([]any)
	models = append(models, "sol-1217", "sol-1224")
	b["models"] = models
	b["unreleased"] = []any{"sol-1201", "sol-1217", "sol-1224"}

	// 为新增未发布成员复制计数，使库文件通过严格加载校验
	counts := b["counts"].(map[string]any)
	for _, taskRaw := range counts {
		taskMap := taskRaw.(map[string]any)
		for _, famRaw := range taskMap {
			famMap := famRaw.(map[string]any)
			src := famMap["sol-1201"]
			famMap["sol-1217"] = src
			famMap["sol-1224"] = src
		}
	}
	if bias == nil {
		bias = map[string]float64{"sol-1201": -0.077, "sol-1217": -0.087, "sol-1224": 0.164}
	}
	if beta == 0 {
		beta = 0.85
	}
	fams := map[string]any{
		"sol-gray": map[string]any{
			"members": []any{"sol-1201", "sol-1217", "sol-1224"},
			"bias":    bias,
			"beta":    beta,
			"clip":    2.5,
		},
	}
	for k, v := range extraFams {
		fams[k] = v
	}
	b["unreleased_families"] = fams
	out, err := json.Marshal(b)
	require.NoError(t, err)
	return out
}

func TestKongFingerprintBankUnreleasedFamiliesValidationAndHotReload(t *testing.T) {
	validJSON := kongFPFamilyBankJSON(t, "v9-test", nil, 0.85, nil)
	bank, err := kongParseFingerprintBank(validJSON, "test")
	require.NoError(t, err)
	require.Equal(t, []string{"sol-1201", "sol-1217", "sol-1224"}, bank.UnreleasedFamiliesSummary()["sol-gray"])
	require.Equal(t, "sol-gray", bank.FamilyOfMember("sol-1224"))
	fname, ok := bank.ParseFamilyClass("family:sol-gray")
	require.True(t, ok)
	require.Equal(t, "sol-gray", fname)

	// 外部含家族库可以无重启热加载覆盖内置无家族库，并可回滚回内置库
	dir := t.TempDir()
	banks, err := newKongFingerprintBanks(kongFingerprintBankJSON, filepath.Join(dir, "bank.json"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bank.next.json"), validJSON, 0o600))
	res, err := banks.Reload(KongFPBankSourceCandidate)
	require.NoError(t, err)
	require.Equal(t, KongFPBankApproved, res.Outcome)
	require.Equal(t, []string{"sol-1201", "sol-1217", "sol-1224"}, res.After.UnreleasedFamilies["sol-gray"])

	resBack, err := banks.Reload(KongFPBankSourceEmbedded)
	require.NoError(t, err)
	require.Equal(t, KongFPBankApproved, resBack.Outcome)
	require.Empty(t, resBack.After.UnreleasedFamilies)

	// 设计 §1.2 加载器允许家族名含点号、beta ∈ (0, 5]、clip ∈ (0, 20]
	var relaxed map[string]any
	require.NoError(t, json.Unmarshal(validJSON, &relaxed))
	relaxed["unreleased_families"] = map[string]any{
		"sol.gray": map[string]any{
			"members": []any{"sol-1201", "sol-1217", "sol-1224"},
			"bias":    map[string]any{"sol-1201": -0.077, "sol-1217": -0.087, "sol-1224": 0.164},
			"beta":    5.0,
			"clip":    20.0,
		},
	}
	relaxedRaw, err := json.Marshal(relaxed)
	require.NoError(t, err)
	relaxedBank, err := kongParseFingerprintBank(relaxedRaw, "relaxed")
	require.NoError(t, err)
	require.Equal(t, "sol.gray", relaxedBank.FamilyOfMember("sol-1201"))

	// 非法配置均被拒绝
	cases := []struct {
		name   string
		mutate func(b map[string]any)
		want   string
	}{
		{"非法家族名含冒号", func(b map[string]any) {
			f := b["unreleased_families"].(map[string]any)
			f["bad:name"] = f["sol-gray"]
		}, "不合法"},
		{"保留家族名group", func(b map[string]any) {
			f := b["unreleased_families"].(map[string]any)
			f["group"] = f["sol-gray"]
			delete(f, "sol-gray")
		}, "不合法"},
		{"模型名含保留前缀family:", func(b map[string]any) {
			b["models"] = append(b["models"].([]any), "family:fake")
		}, "保留"},
		{"成员非未发布类", func(b map[string]any) {
			f := b["unreleased_families"].(map[string]any)["sol-gray"].(map[string]any)
			f["members"] = []any{"sol-1201", "gpt-6.2-sol"}
			f["bias"] = map[string]any{"sol-1201": 0.0, "gpt-6.2-sol": 0.0}
		}, "models 与 unreleased"},
		{"bias绝对和超限", func(b map[string]any) {
			f := b["unreleased_families"].(map[string]any)["sol-gray"].(map[string]any)
			f["bias"] = map[string]any{"sol-1201": 0.0, "sol-1217": 0.0, "sol-1224": 0.000002}
		}, "bias 绝对和"},
		{"beta超5", func(b map[string]any) {
			f := b["unreleased_families"].(map[string]any)["sol-gray"].(map[string]any)
			f["beta"] = 5.1
		}, "beta"},
		{"clip超20", func(b map[string]any) {
			f := b["unreleased_families"].(map[string]any)["sol-gray"].(map[string]any)
			f["clip"] = 20.1
		}, "clip"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var m map[string]any
			require.NoError(t, json.Unmarshal(validJSON, &m))
			tc.mutate(m)
			raw, err := json.Marshal(m)
			require.NoError(t, err)
			_, err = kongParseFingerprintBank(raw, "bad")
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestKongDowngradeGuardFamilyContract(t *testing.T) {
	bank, err := kongParseFingerprintBank(kongFPFamilyBankJSON(t, "v9", nil, 0.85, nil), "test")
	require.NoError(t, err)

	rFam := &KongFingerprintTestResult{
		Execution: KongFingerprintExecCompleted,
		Verdict:   KongFingerprintVerdictMismatch,
		Decided:   "family:sol-gray",
	}
	require.Equal(t, kongGuardFPInconclusive, kongGuardClassify(rFam, "gpt-6.2-astra", bank))
	require.Equal(t, kongGuardFPInconclusive, kongGuardClassify(rFam, "gpt-6.2-astra", nil))

	// 难分一对仍走既有正常路径
	rPair := &KongFingerprintTestResult{
		Execution: KongFingerprintExecCompleted,
		Verdict:   KongFingerprintVerdictInconclusive,
		EndReason: kongFingerprintEndPairUnresolved,
		Decided:   "gpt-6-astra|gpt-6.1-sol",
	}
	require.Equal(t, kongGuardFPNormal, kongGuardClassify(rPair, "gpt-6.1-sol", bank))
}

func TestKongFPMCompletionSummaryRestoresCategories(t *testing.T) {
	bank := kongFPTestBank(t)
	// 1. 即使探测原文丢失且换了库，completion_summary 仍完整还原已发布回报名映射
	ev := kongFPMClassify(bank, KongFPMTestFacts{
		TestID:      "t-rm",
		StartedAt:   kongFPMT0,
		Target:      "gpt-6.2-sol",
		Execution:   KongFingerprintExecCompleted,
		EndReason:   kongFingerprintEndReportedMismatch,
		Verdict:     KongFingerprintVerdictMismatch,
		RuleVersion: "3",
		Threshold:   0.10,
		CompletionSummary: &KongFPCompletionSummary{
			ValidPartCount:   0,
			ReportedMismatch: &KongFPReportedMismatchSummary{Raw: "gpt-6.2-astra-2026-12-01", Kind: "published", Model: "gpt-6.2-astra"},
		},
	})
	require.Equal(t, KongFPMCategorySuspectSwitch, ev.Category)
	require.Equal(t, "gpt-6.2-astra", ev.SwitchedTo)

	// 2. 多未发布项合并：有 completion_summary 时精确区分 0.995 vs 0.571
	evMerge := kongFPMClassify(bank, KongFPMTestFacts{
		TestID:      "t-merge",
		StartedAt:   kongFPMT0,
		Target:      "gpt-6.2-sol",
		Execution:   KongFingerprintExecCompleted,
		Verdict:     KongFingerprintVerdictInconclusive,
		RuleVersion: "3",
		Threshold:   0.10,
		CompletionSummary: &KongFPCompletionSummary{
			ValidPartCount: 2,
			UnreleasedMerge: &KongFPUnreleasedMergeSummary{
				AllValidInUnreleased: true,
				CumProb:              0.9947,
				Confident:            true,
				Hits:                 []string{"family:sol-gray", "sol-x"},
			},
		},
	})
	require.Equal(t, KongFPMCategorySuspectNew, evMerge.Category)
	require.Contains(t, evMerge.Signals, "fingerprint:family:sol-gray|sol-x")

	evUnsure := kongFPMClassify(bank, KongFPMTestFacts{
		TestID:      "t-unsure",
		StartedAt:   kongFPMT0,
		Target:      "gpt-6.2-sol",
		Execution:   KongFingerprintExecCompleted,
		Verdict:     KongFingerprintVerdictInconclusive,
		RuleVersion: "3",
		Threshold:   0.10,
		CompletionSummary: &KongFPCompletionSummary{
			ValidPartCount: 2,
			UnreleasedMerge: &KongFPUnreleasedMergeSummary{
				AllValidInUnreleased: true,
				CumProb:              0.5714,
				Confident:            false,
				Hits:                 []string{"family:sol-gray", "sol-x"},
			},
		},
	})
	require.Equal(t, KongFPMCategorySuspectUnsure, evUnsure.Category)
}

// 构造带有两个独立未发布家族（sol-gray 与 alt-gray）的测试库用于跨家族与滑窗测试。
func kongFPSubversionTestBank(t *testing.T, builtAt string, bias map[string]float64, beta float64) *KongFingerprintBank {
	t.Helper()
	var b map[string]any
	require.NoError(t, json.Unmarshal(kongFingerprintBankJSON, &b))
	b["built_at"] = builtAt
	models := b["models"].([]any)
	models = append(models, "sol-1217", "sol-1224", "alt-1", "alt-2")
	b["models"] = models
	b["unreleased"] = []any{"sol-1201", "sol-1217", "sol-1224", "alt-1", "alt-2"}
	counts := b["counts"].(map[string]any)
	for _, taskRaw := range counts {
		taskMap := taskRaw.(map[string]any)
		for _, famRaw := range taskMap {
			famMap := famRaw.(map[string]any)
			src := famMap["sol-1201"]
			for _, m := range []string{"sol-1217", "sol-1224", "alt-1", "alt-2"} {
				famMap[m] = src
			}
		}
	}
	if bias == nil {
		bias = map[string]float64{"sol-1201": 0, "sol-1217": 0, "sol-1224": 0}
	}
	if beta == 0 {
		beta = 1.0
	}
	b["unreleased_families"] = map[string]any{
		"sol-gray": map[string]any{
			"members": []any{"sol-1201", "sol-1217", "sol-1224"},
			"bias":    bias,
			"beta":    beta,
			"clip":    2.5,
		},
		"alt-gray": map[string]any{
			"members": []any{"alt-1", "alt-2"},
			"bias":    map[string]float64{"alt-1": 0, "alt-2": 0},
			"beta":    1.0,
			"clip":    2.5,
		},
	}
	raw, err := json.Marshal(b)
	require.NoError(t, err)
	bank, err := kongParseFingerprintBank(raw, "test")
	require.NoError(t, err)
	return bank
}

func kongFPSynthScores(bank *KongFingerprintBank, overrides map[string]float64) map[string]float64 {
	s := make(map[string]float64, len(bank.Models))
	for _, m := range bank.Models {
		s[m] = -120.0
	}
	for k, v := range overrides {
		s[k] = v
	}
	return s
}

func kongFPReplayTest(bank *KongFingerprintBank, vid string, at time.Time, category string, scores map[string]float64, answerText string) KongFPMReplayTest {
	return KongFPMReplayTest{
		VerificationID: vid,
		AccountID:      15,
		TargetModel:    "gpt-6.2-sol",
		StartedAt:      at,
		FinishedAt:     at.Add(time.Minute),
		RuleVersion:    "3",
		Threshold:      0.50,
		Category:       category,
		CompletionSummary: &KongFPCompletionSummary{
			ValidPartCount: 1,
		},
		Parts: []KongFPMReplayPart{{
			VerificationID: vid,
			PartIndex:      1,
			CreatedAt:      at.Add(30 * time.Second),
			AnswerText:     answerText,
			Valid:          true,
			Scores:         scores,
			LibraryDigest:  bank.Digest(),
		}},
	}
}

func TestKongFPMSubversionFourStepTreeIndirectSwitchAndCrossFamily(t *testing.T) {
	bank := kongFPSubversionTestBank(t, "v9-a", nil, 1.0)
	ans := kongFPGoldenText(t, "sol-1201#0")
	s1217 := kongFPSynthScores(bank, map[string]float64{"sol-1217": -100.0, "sol-1224": -102.0, "sol-1201": -103.0})
	s1224 := kongFPSynthScores(bank, map[string]float64{"sol-1224": -100.0, "sol-1217": -102.0, "sol-1201": -103.0})
	sAlt := kongFPSynthScores(bank, map[string]float64{"alt-1": -100.0, "alt-2": -102.0})

	ep := &KongFPMEpisode{ID: "ep-1", AccountID: 15, Model: "gpt-6.2-sol", StartedAt: kongFPMT0}
	var prior []KongFPMReplayTest
	t0 := kongFPMT0

	// 1. 5 份 sol-1217 -> collecting；中间穿插 1 次 B 类（normal）与 1 次 B 类（unmeasured），不截断、不贡献
	for i := 0; i < 5; i++ {
		rt := kongFPReplayTest(bank, "v1217-"+string(rune('a'+i)), t0.Add(time.Duration(i)*time.Hour), KongFPMCategorySuspectNew, s1217, ans)
		kongFPMApplyTestOnAlignedBaseline(ep, bank, prior, rt, rt.FinishedAt)
		prior = append(prior, rt)
	}
	require.NotNil(t, ep.Subversion)
	require.Equal(t, "collecting", ep.Subversion.State)
	require.Nil(t, ep.Subversion.Member, "collecting 状态 member 必须为 nil 以序列化成 JSON null")
	rawCollecting, err := json.Marshal(ep.Subversion)
	require.NoError(t, err)
	require.Contains(t, string(rawCollecting), `"member":null`)
	require.Equal(t, 5, ep.Subversion.Parts)

	bNorm := kongFPReplayTest(bank, "v-norm", t0.Add(5*time.Hour), KongFPMCategoryNormal, s1217, ans)
	kongFPMApplyTestOnAlignedBaseline(ep, bank, prior, bNorm, bNorm.FinishedAt)
	prior = append(prior, bNorm)
	require.Equal(t, 5, ep.Subversion.Parts, "B 类 normal 绝不贡献样本")

	// 第 6 份 sol-1217 -> confirmed(sol-1217)
	t6 := kongFPReplayTest(bank, "v1217-f", t0.Add(6*time.Hour), KongFPMCategorySuspectNew, s1217, ans)
	kongFPMApplyTestOnAlignedBaseline(ep, bank, prior, t6, t6.FinishedAt)
	prior = append(prior, t6)
	require.Equal(t, "confirmed", ep.Subversion.State)
	require.Equal(t, "sol-1217", ep.Subversion.MemberValue())
	confirmedAt := ep.FamilySpan.LastConfirmed.At

	// 再来一次 B 类（unmeasured）绝不刷新 last_confirmed.at
	bUnm := kongFPReplayTest(bank, "v-unm", t0.Add(6*time.Hour+30*time.Minute), KongFPMCategoryUnmeasured, s1217, ans)
	kongFPMApplyTestOnAlignedBaseline(ep, bank, prior, bUnm, bUnm.FinishedAt)
	prior = append(prior, bUnm)
	require.Equal(t, confirmedAt, ep.FamilySpan.LastConfirmed.At)

	// 2. 间接热切：连续注入 sol-1224，先经 ambiguous（保留上次确认 sol-1217），再锁定 sol-1224 触发一次 observed_switch
	sawAmbiguous := false
	for i := 0; i < 8; i++ {
		rt := kongFPReplayTest(bank, "v1224-"+string(rune('a'+i)), t0.Add(time.Duration(7+i)*time.Hour), KongFPMCategorySuspectNew, s1224, ans)
		kongFPMApplyTestOnAlignedBaseline(ep, bank, prior, rt, rt.FinishedAt)
		prior = append(prior, rt)
		if ep.Subversion.State == "ambiguous" {
			sawAmbiguous = true
			require.Nil(t, ep.Subversion.Member)
			require.NotNil(t, ep.Subversion.LastConfirmed)
			require.Equal(t, "sol-1217", ep.Subversion.LastConfirmed.Member)
		}
	}
	require.True(t, sawAmbiguous, "热切过程应先经过 ambiguous")
	require.Equal(t, "confirmed", ep.Subversion.State)
	require.Equal(t, "sol-1224", ep.Subversion.MemberValue())
	switches := 0
	for _, h := range ep.SubversionHistory {
		if h.Kind == "observed_switch" {
			switches++
			require.Equal(t, "sol-1217", h.From)
			require.Equal(t, "sol-1224", h.To)
		}
	}
	require.Equal(t, 1, switches)

	// 3. 跨家族 A 类替换：F confirmed(sol-1224) -> G×1 -> F×6，应记两次 cleared(family_changed) 且不制造虚假同家族切换
	g1 := kongFPReplayTest(bank, "valt-1", t0.Add(16*time.Hour), KongFPMCategorySuspectNew, sAlt, ans)
	kongFPMApplyTestOnAlignedBaseline(ep, bank, prior, g1, g1.FinishedAt)
	prior = append(prior, g1)
	require.Equal(t, "alt-gray", ep.FamilySpan.Family)
	require.Nil(t, ep.FamilySpan.LastConfirmed)

	for i := 0; i < 6; i++ {
		rt := kongFPReplayTest(bank, "v1224-r-"+string(rune('a'+i)), t0.Add(time.Duration(17+i)*time.Hour), KongFPMCategorySuspectNew, s1224, ans)
		kongFPMApplyTestOnAlignedBaseline(ep, bank, prior, rt, rt.FinishedAt)
		prior = append(prior, rt)
	}
	require.Equal(t, "sol-gray", ep.FamilySpan.Family)
	require.Equal(t, "confirmed", ep.Subversion.State)
	require.Equal(t, "sol-1224", ep.Subversion.MemberValue())
	clearedFam := 0
	for _, h := range ep.SubversionHistory {
		if h.Kind == "cleared" && h.Reason == "family_changed" {
			clearedFam++
		}
	}
	require.Equal(t, 2, clearedFam, "F->G 与 G->F 各应记录一次 cleared(family_changed)")
}

// 验收：待写测试 T 在 B1 挂起，换库到 B2（无论存活刷新还是崩溃重启恢复）产生 100% 相同的快照、书签与历史类型。
func TestKongFPMSubversionPendingReloadMatchesCrashRestart(t *testing.T) {
	ans := kongFPGoldenText(t, "sol-1201#0")
	// B1 偏置使前 6 份确认 sol-1217；B2 偏置按 S+bias 略偏向 sol-1224 使前 6 份仍为 sol-1217，加入第 7 份强 sol-1224 后翻转为 confirmed(sol-1224)
	b1JSON := kongFPFamilyBankJSON(t, "B1", map[string]float64{"sol-1201": 0, "sol-1217": 0, "sol-1224": 0}, 1.8, nil)
	b2JSON := kongFPFamilyBankJSON(t, "B2", map[string]float64{"sol-1201": 0, "sol-1217": -0.01, "sol-1224": 0.01}, 1.8, nil)
	b1, err := kongParseFingerprintBank(b1JSON, "b1")
	require.NoError(t, err)
	b2, err := kongParseFingerprintBank(b2JSON, "b2")
	require.NoError(t, err)

	// beta=1.8 时，前 6 份差值 0.32 -> Z=1.92 (B1) / 1.80 (B2) 均 > tau=0.95；第 7 份 delta 差 -5.0 直接翻转至 confirmed(sol-1224)
	sPre := kongFPSynthScores(b1, map[string]float64{"sol-1217": -100.0, "sol-1224": -100.32, "sol-1201": -104.0})
	sT := kongFPSynthScores(b1, map[string]float64{"sol-1224": -95.0, "sol-1217": -105.0, "sol-1201": -100.0})
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bank.json"), b1JSON, 0o600))
	banksLive, err := newKongFingerprintBanks(kongFingerprintBankJSON, filepath.Join(dir, "bank.json"))
	require.NoError(t, err)

	shownAt := kongFPMT0
	preTests := make([]KongFPMReplayTest, 0, 6)
	epBase := &KongFPMEpisode{
		ID: "ep-p", AccountID: 15, Model: "gpt-6.2-sol", StartedAt: kongFPMT0, ShownAt: &shownAt,
		Shown: &KongFPMShown{Category: KongFPMCategorySuspectNew, Since: kongFPMT0},
	}
	for i := 0; i < 6; i++ {
		rt := kongFPReplayTest(b1, "pre-"+string(rune('a'+i)), kongFPMT0.Add(time.Duration(i)*time.Hour), KongFPMCategorySuspectNew, sPre, ans)
		kongFPMApplyTestOnAlignedBaseline(epBase, b1, preTests, rt, rt.FinishedAt)
		preTests = append(preTests, rt)
	}
	require.Equal(t, "confirmed", epBase.Subversion.State)
	require.Equal(t, "sol-1217", epBase.Subversion.MemberValue())

	preForB2 := make([]KongFPMReplayTest, len(preTests))
	for i := range preTests {
		preForB2[i] = preTests[i]
		preForB2[i].Parts = append([]KongFPMReplayPart(nil), preTests[i].Parts...)
		preForB2[i].Parts[0].LibraryDigest = b2.Digest()
	}
	t7 := kongFPReplayTest(b2, "t7", kongFPMT0.Add(6*time.Hour), KongFPMCategorySuspectNew, sT, ans)

	// 路径 A（存活待写 + 真实 SaveMonitorBatch 失败 + 换库到 B2 + 恢复后提交）
	storeLive := &kongFPMFakeStore{
		loaded: KongFPMLoaded{
			Pairs:    []KongFPMPair{{AccountID: 15, Model: "gpt-6.2-sol", EpisodeID: "ep-p", IncludedAt: kongFPMT0}},
			Episodes: []KongFPMEpisode{kongFPMCloneEpisode(*epBase)},
			Meta:     &KongFPMMeta{BaselineSeq: 1, LastActiveBaseline: kongFPMCurrentBaseline(b1)},
		},
		episodeTests: map[string][]KongFPMReplayTest{"ep-p": preForB2},
	}
	mLive := newKongFingerprintMonitor(KongFingerprintMonitorConfig{Models: []string{"gpt-6.2-sol"}, Interval: 6 * time.Hour, Novelty: 0.50},
		banksLive, nil, nil, nil, storeLive)
	mLive.now = func() time.Time { return kongFPMT0.Add(7 * time.Hour) }
	require.True(t, mLive.recover())

	// 首次归类在 B1 遭遇 SaveMonitorBatch 失败：Status() 必须隐藏未提交的切换与 recent
	storeLive.fail = true
	mLive.mu.Lock()
	mLive.enqueuePendingTestLocked("ep-p", t7, false, t7.FinishedAt)
	mLive.reconcileOpenEpisodesLocked(context.Background(), kongFPMT0.Add(6*time.Hour+5*time.Minute))
	require.False(t, mLive.flushLocked())
	mLive.mu.Unlock()
	stFail := mLive.Status()
	require.Nil(t, stFail.Accounts[0].Models[0].Episode.Subversion)
	require.True(t, stFail.Accounts[0].Models[0].Episode.SubversionPending)
	for _, ev := range stFail.Recent {
		require.NotEqual(t, "subversion_switch", ev.Kind, "未持久化切换绝不进入 recent")
	}

	// 换库到 B2 并在不同时刻恢复落盘
	storeLive.fail = false
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bank.next.json"), b2JSON, 0o600))
	banksLive.attachReloadHooks(mLive.onBankApproved, mLive.currentBaselineSeq)
	res, err := banksLive.Reload(KongFPBankSourceCandidate)
	require.NoError(t, err)
	require.Equal(t, KongFPBankApproved, res.Outcome)
	mLive.mu.Lock()
	mLive.reconcileOpenEpisodesLocked(context.Background(), kongFPMT0.Add(8*time.Hour))
	require.True(t, mLive.flushLocked())
	liveEp := kongFPMCloneEpisode(*mLive.episodes["ep-p"])
	mLive.mu.Unlock()
	liveStatus := mLive.Status()

	// 路径 B（崩溃后在 B2 下启动补归类 T7，不同恢复时刻）
	dir2 := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir2, "bank.json"), b2JSON, 0o600))
	banksRestart, err := newKongFingerprintBanks(kongFingerprintBankJSON, filepath.Join(dir2, "bank.json"))
	require.NoError(t, err)
	storeRestart2 := &kongFPMFakeStore{
		loaded: KongFPMLoaded{
			Pairs:    []KongFPMPair{{AccountID: 15, Model: "gpt-6.2-sol", EpisodeID: "ep-p", IncludedAt: kongFPMT0}},
			Episodes: []KongFPMEpisode{kongFPMCloneEpisode(*epBase)},
			Meta:     &KongFPMMeta{BaselineSeq: 1, LastActiveBaseline: kongFPMCurrentBaseline(b1)},
		},
		pending: []KongFPMStoredTest{{
			AccountID:  15,
			FinishedAt: t7.FinishedAt,
			Facts: KongFPMTestFacts{
				TestID:             "t7",
				StartedAt:          t7.StartedAt,
				Target:             "gpt-6.2-sol",
				Execution:          KongFingerprintExecCompleted,
				Verdict:            KongFingerprintVerdictMismatch,
				FingerprintDecided: "family:sol-gray",
				RuleVersion:        "3",
				Threshold:          0.50,
				Unreleased:         []string{"sol-1201", "sol-1217", "sol-1224"},
				UnreleasedFamilies: map[string][]string{"sol-gray": {"sol-1201", "sol-1217", "sol-1224"}},
				LibraryDigest:      b2.Digest(),
				CompletionSummary:  &KongFPCompletionSummary{ValidPartCount: 1},
				Parts: []KongFingerprintRunPart{{
					PartIndex:  1,
					CreatedAt:  t7.Parts[0].CreatedAt,
					AnswerText: ans,
					Valid:      true,
					Scores:     sT,
					Persisted:  true,
				}},
			},
		}},
		episodeTests: map[string][]KongFPMReplayTest{"ep-p": preForB2},
	}
	mRestart2 := newKongFingerprintMonitor(KongFingerprintMonitorConfig{Models: []string{"gpt-6.2-sol"}, Interval: 6 * time.Hour, Novelty: 0.50},
		banksRestart, nil, nil, nil, storeRestart2)
	mRestart2.now = func() time.Time { return kongFPMT0.Add(9 * time.Hour) }
	require.True(t, mRestart2.recover())
	mRestart2.mu.Lock()
	restartEp := kongFPMCloneEpisode(*mRestart2.episodes["ep-p"])
	mRestart2.mu.Unlock()
	restartStatus := mRestart2.Status()

	// 核心断言：存活路径与崩溃重启路径产生完全相同的快照、书签时刻、历史类型与 recent 切换事件！
	require.Equal(t, liveEp.Subversion.State, restartEp.Subversion.State)
	require.Equal(t, liveEp.Subversion.MemberValue(), restartEp.Subversion.MemberValue())
	require.Equal(t, liveEp.FamilySpan.LastConfirmed.At, restartEp.FamilySpan.LastConfirmed.At)
	require.Equal(t, len(liveEp.SubversionHistory), len(restartEp.SubversionHistory))
	for i := range liveEp.SubversionHistory {
		require.Equal(t, liveEp.SubversionHistory[i].Kind, restartEp.SubversionHistory[i].Kind)
		require.Equal(t, liveEp.SubversionHistory[i].From, restartEp.SubversionHistory[i].From)
		require.Equal(t, liveEp.SubversionHistory[i].To, restartEp.SubversionHistory[i].To)
	}
	require.Equal(t, "observed_switch", liveEp.SubversionHistory[len(liveEp.SubversionHistory)-1].Kind)
	findSwitch := func(st KongFPMStatus) *KongFPMSubversionSwitchEvent {
		for _, ev := range st.Recent {
			if ev.Kind == "subversion_switch" {
				return ev.Subversion
			}
		}
		return nil
	}
	require.Equal(t, findSwitch(liveStatus), findSwitch(restartStatus))
	require.NotNil(t, findSwitch(liveStatus))
}

// 验收：外部库 -> 内置库 -> 外部库 -> 内置库 均经启动选库切换时，baseline_seq 单调递增且同基线重启复用不递增。
func TestKongFPMSubversionBaselineSeqStartupRoundTrip(t *testing.T) {
	b1JSON := kongFPFamilyBankJSON(t, "B1", nil, 0.85, nil)
	dir := t.TempDir()
	bankPath := filepath.Join(dir, "bank.json")

	var persistedMeta *KongFPMMeta
	boot := func(withExternal bool) int64 {
		if withExternal {
			require.NoError(t, os.WriteFile(bankPath, b1JSON, 0o600))
		} else {
			_ = os.Remove(bankPath)
		}
		banks, err := newKongFingerprintBanks(kongFingerprintBankJSON, bankPath)
		require.NoError(t, err)
		store := &kongFPMFakeStore{loaded: KongFPMLoaded{Meta: persistedMeta}}
		m := newKongFingerprintMonitor(KongFingerprintMonitorConfig{Models: []string{"gpt-6.2-sol"}, Interval: 6 * time.Hour, Novelty: 0.10},
			banks, nil, nil, nil, store)
		require.True(t, m.recover())
		for _, batch := range store.batches {
			if batch.Meta != nil {
				mc := *batch.Meta
				persistedMeta = &mc
			}
		}
		return m.currentBaselineSeq()
	}

	require.Equal(t, int64(1), boot(true), "首次外部库")
	require.Equal(t, int64(1), boot(true), "同基线重启复用 baseline_seq")
	require.Equal(t, int64(2), boot(false), "切回内置库递增")
	require.Equal(t, int64(3), boot(true), "再切回外部库递增")
	require.Equal(t, int64(4), boot(false), "再次切回内置库递增")
}

// 验收：无挑战身份变化 U1 -> 空 -> U2 触发 hard_cut；写库失败时立即置 subversion_pending=true 对外隐藏旧子版本。
func TestKongFPMSubversionIdentityChangeAndWriteFailure(t *testing.T) {
	b1JSON := kongFPFamilyBankJSON(t, "B1", nil, 0.85, nil)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bank.json"), b1JSON, 0o600))
	banks, err := newKongFingerprintBanks(kongFingerprintBankJSON, filepath.Join(dir, "bank.json"))
	require.NoError(t, err)
	b1 := banks.Current()
	base := kongFPMCurrentBaseline(b1)
	shownAt := kongFPMT0

	mem := "sol-1224"
	ep := KongFPMEpisode{
		ID: "ep-id", AccountID: 15, Model: "gpt-6.2-sol", StartedAt: kongFPMT0, ShownAt: &shownAt,
		Shown: &KongFPMShown{Category: KongFPMCategorySuspectNew, Since: kongFPMT0},
		FamilySpan: &KongFPMFamilySpan{
			Family: "sol-gray", StartedAt: kongFPMT0, StartVerificationID: "v1",
			LastConfirmed: &KongFPMLastConfirmed{Member: "sol-1224", At: kongFPMT0, BankDigest: b1.Digest(), RuleVersion: 1},
		},
		Subversion: &KongFPMSubversionSnapshot{
			Family: "sol-gray", State: "confirmed", Member: &mem, Parts: 6, MinParts: 6, WindowSize: 10, BankDigest: b1.Digest(),
		},
		SubversionHistory: []KongFPMSubversionHistoryEntry{
			{Kind: "observed_switch", At: kongFPMT0, Family: "sol-gray", From: "sol-1217", To: "sol-1224", BankDigest: b1.Digest()},
		},
		EvalBaseline: &base,
	}
	store := &kongFPMFakeStore{
		loaded: KongFPMLoaded{
			Pairs:      []KongFPMPair{{AccountID: 15, Model: "gpt-6.2-sol", EpisodeID: "ep-id", IncludedAt: kongFPMT0}},
			Episodes:   []KongFPMEpisode{ep},
			Meta:       &KongFPMMeta{BaselineSeq: 1, LastActiveBaseline: base},
			Identities: map[int64]string{15: "acct:u1"},
		},
	}
	m := newKongFingerprintMonitor(KongFingerprintMonitorConfig{Models: []string{"gpt-6.2-sol"}, Interval: 6 * time.Hour, Novelty: 0.10},
		banks, nil, nil, nil, store)
	m.now = func() time.Time { return kongFPMT0.Add(time.Hour) }
	require.True(t, m.recover())

	// 空身份不覆盖 last_known_identity
	accEmpty := kongFPMAccount(15, true)
	m.observeIdentity(accEmpty, kongFPMT0.Add(10*time.Minute))
	require.Equal(t, "acct:u1", m.identities[15])
	require.NotNil(t, m.episodes["ep-id"].FamilySpan)

	// U1 -> U2 时写库失败：Status() 隐藏 subversion 并置 pending=true，同时仅保留既有已持久化正式历史，不提前泄露未提交 cleared
	store.fail = true
	accU2 := kongFPMAccount(15, true)
	accU2.Credentials["chatgpt_account_id"] = "u2"
	m.observeIdentity(accU2, kongFPMT0.Add(20*time.Minute))
	require.Equal(t, "acct:u2", m.identities[15])

	st := m.Status()
	require.Len(t, st.Accounts, 1)
	gotEp := st.Accounts[0].Models[0].Episode
	require.NotNil(t, gotEp)
	require.Nil(t, gotEp.Subversion)
	require.Nil(t, gotEp.FamilySpan, "身份待写期间必须隐藏活动 family_span 与书签")
	require.True(t, gotEp.SubversionPending)
	require.Len(t, gotEp.SubversionHistory, 1, "写失败期间仅展示此前正式持久化的历史，不提前泄露未提交 cleared")

	// DB 恢复后重试提交：恰好新增一条 cleared(identity_changed) 且 SubversionPending 自动清零（即使后续无新测试）
	store.fail = false
	m.mu.Lock()
	m.reconcileOpenEpisodesLocked(context.Background(), kongFPMT0.Add(30*time.Minute))
	require.True(t, m.flushLocked())
	m.mu.Unlock()

	stOK := m.Status()
	gotOK := stOK.Accounts[0].Models[0].Episode
	require.NotNil(t, gotOK)
	require.False(t, gotOK.SubversionPending, "身份硬边界成功落盘后 pending 必须自动清除")
	require.Nil(t, gotOK.Subversion)
	require.Len(t, gotOK.SubversionHistory, 2)
	require.Equal(t, "cleared", gotOK.SubversionHistory[1].Kind)
	require.Equal(t, "identity_changed", gotOK.SubversionHistory[1].Reason)
	require.Empty(t, gotOK.SubversionHistory[1].TriggerVID, "无挑战身份截断历史不得把时间戳填入 trigger_vid")
}

// 回归：category_changed 触发测试在换库重放时必须被显式排除（避免 5 份误算成 6 份），同时同刻 identity_changed 后的测试照常纳入。
func TestKongFPMSubversionReplayExcludesCategoryChangedTrigger(t *testing.T) {
	bank := kongFPSubversionTestBank(t, "v9-cut", nil, 1.0)
	ans := kongFPGoldenText(t, "sol-1201#0")
	s1224 := kongFPSynthScores(bank, map[string]float64{"sol-1224": -100.0, "sol-1217": -102.0, "sol-1201": -103.0})

	cutAt := kongFPMT0.Add(time.Hour)
	ep := &KongFPMEpisode{
		ID: "ep-cut", AccountID: 15, Model: "gpt-6.2-sol", StartedAt: kongFPMT0,
		HardCuts: []KongFPMHardCut{{At: cutAt, Kind: "category_changed", TriggerVID: "t2-trigger"}},
	}
	tests := []KongFPMReplayTest{
		kongFPReplayTest(bank, "t2-trigger", cutAt, KongFPMCategorySuspectNew, s1224, ans),
	}
	for i := 0; i < 5; i++ {
		tests = append(tests, kongFPReplayTest(bank, "t-after-"+string(rune('a'+i)), cutAt.Add(time.Duration(i+1)*time.Hour), KongFPMCategorySuspectNew, s1224, ans))
	}
	kongFPMAlignEpisodeBaseline(ep, bank, 2, tests, cutAt.Add(10*time.Hour))
	require.NotNil(t, ep.Subversion)
	require.Equal(t, "collecting", ep.Subversion.State, "排除触发测试后仅剩 5 份，不能误确认")
	require.Equal(t, 5, ep.Subversion.Parts)

	// 换作 identity_changed 同刻硬边界，未命中 TriggerVID 的合法测试应全部保留（6 份确认）
	epIdent := &KongFPMEpisode{
		ID: "ep-ident", AccountID: 15, Model: "gpt-6.2-sol", StartedAt: kongFPMT0,
		HardCuts: []KongFPMHardCut{{At: cutAt, Kind: "identity_changed"}},
	}
	kongFPMAlignEpisodeBaseline(epIdent, bank, 2, tests, cutAt.Add(10*time.Hour))
	require.NotNil(t, epIdent.Subversion)
	require.Equal(t, "confirmed", epIdent.Subversion.State)
	require.Equal(t, 6, epIdent.Subversion.Parts)
}

// 回归：EpisodeTests 读取失败时阻止对应分类/段提前提交，恢复后正常按 C 类截断。
func TestKongFPMSubversionEpisodeTestsReadFailureBlocksCommit(t *testing.T) {
	b1JSON := kongFPFamilyBankJSON(t, "B1", nil, 0.85, nil)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bank.json"), b1JSON, 0o600))
	banks, err := newKongFingerprintBanks(kongFingerprintBankJSON, filepath.Join(dir, "bank.json"))
	require.NoError(t, err)
	b1 := banks.Current()
	base := kongFPMCurrentBaseline(b1)
	shownAt := kongFPMT0
	mem := "sol-1224"
	ep := KongFPMEpisode{
		ID: "ep-blk", AccountID: 15, Model: "gpt-6.2-sol", StartedAt: kongFPMT0, ShownAt: &shownAt,
		Shown: &KongFPMShown{Category: KongFPMCategorySuspectNew, Since: kongFPMT0},
		FamilySpan: &KongFPMFamilySpan{
			Family: "sol-gray", StartedAt: kongFPMT0, StartVerificationID: "v1",
			LastConfirmed: &KongFPMLastConfirmed{Member: mem, At: kongFPMT0, BankDigest: b1.Digest(), RuleVersion: 1},
		},
		Subversion: &KongFPMSubversionSnapshot{
			Family: "sol-gray", State: "confirmed", Member: &mem, Parts: 6, MinParts: 6, WindowSize: 10, BankDigest: b1.Digest(),
		},
		EvalBaseline: &base,
	}
	store := &kongFPMFakeStore{
		loaded: KongFPMLoaded{
			Pairs:    []KongFPMPair{{AccountID: 15, Model: "gpt-6.2-sol", EpisodeID: "ep-blk", IncludedAt: kongFPMT0}},
			Episodes: []KongFPMEpisode{ep},
			Meta:     &KongFPMMeta{BaselineSeq: 1, LastActiveBaseline: base},
		},
		failEpTests: true,
	}
	m := newKongFingerprintMonitor(KongFingerprintMonitorConfig{Models: []string{"gpt-6.2-sol"}, Interval: 6 * time.Hour, Novelty: 0.10},
		banks, nil, nil, nil, store)
	m.now = func() time.Time { return kongFPMT0.Add(time.Hour) }
	require.True(t, m.recover())

	// 塞入一次 C 类（suspect_unsure）测试并触发对账 + flush：因 EpisodeTests 失败，其分类绝不可提前落库
	cTest := KongFPMReplayTest{
		VerificationID: "t-c1", AccountID: 15, TargetModel: "gpt-6.2-sol",
		StartedAt: kongFPMT0.Add(time.Hour), FinishedAt: kongFPMT0.Add(time.Hour + time.Minute),
		Category: KongFPMCategorySuspectUnsure,
	}
	m.mu.Lock()
	m.dirty.cls["t-c1"] = KongFPMEvidence{Category: KongFPMCategorySuspectUnsure, EpisodeID: "ep-blk"}
	m.dirty.episodes["ep-blk"] = m.episodes["ep-blk"]
	m.enqueuePendingTestLocked("ep-blk", cTest, false, cTest.FinishedAt)
	m.reconcileOpenEpisodesLocked(context.Background(), kongFPMT0.Add(time.Hour+2*time.Minute))
	require.False(t, m.flushLocked())
	m.mu.Unlock()
	require.False(t, store.classifiedIDs["t-c1"], "对账读历史失败时分类绝不能提前提交")

	// 恢复读历史后重试：分类与 C 类截断同批落盘
	store.failEpTests = false
	m.mu.Lock()
	m.reconcileOpenEpisodesLocked(context.Background(), kongFPMT0.Add(time.Hour+5*time.Minute))
	require.True(t, m.flushLocked())
	m.mu.Unlock()
	require.True(t, store.classifiedIDs["t-c1"])
	require.Nil(t, m.episodes["ep-blk"].FamilySpan)
	require.Equal(t, "cleared", m.episodes["ep-blk"].SubversionHistory[0].Kind)
}

// 回归：家族仅更名且确认成员不变时保留原 last_confirmed.at 且不产生 bank_reinterpreted。
func TestKongFPMSubversionFamilyRenamePreservesConfirmedAt(t *testing.T) {
	b1JSON := kongFPFamilyBankJSON(t, "B1", map[string]float64{"sol-1201": 0, "sol-1217": 0, "sol-1224": 0}, 1.0, nil)
	var b2Map map[string]any
	require.NoError(t, json.Unmarshal(b1JSON, &b2Map))
	b2Map["built_at"] = "B2-renamed"
	fams := b2Map["unreleased_families"].(map[string]any)
	fams["sol-gray-v2"] = fams["sol-gray"]
	delete(fams, "sol-gray")
	b2JSON, err := json.Marshal(b2Map)
	require.NoError(t, err)

	b1, err := kongParseFingerprintBank(b1JSON, "b1")
	require.NoError(t, err)
	b2, err := kongParseFingerprintBank(b2JSON, "b2")
	require.NoError(t, err)

	ans := kongFPGoldenText(t, "sol-1201#0")
	s1224 := kongFPSynthScores(b1, map[string]float64{"sol-1224": -100.0, "sol-1217": -102.0, "sol-1201": -103.0})
	ep := &KongFPMEpisode{ID: "ep-ren", AccountID: 15, Model: "gpt-6.2-sol", StartedAt: kongFPMT0}
	var tests []KongFPMReplayTest
	for i := 0; i < 6; i++ {
		rt := kongFPReplayTest(b1, "vr-"+string(rune('a'+i)), kongFPMT0.Add(time.Duration(i)*time.Hour), KongFPMCategorySuspectNew, s1224, ans)
		kongFPMApplyTestOnAlignedBaseline(ep, b1, tests, rt, rt.FinishedAt)
		tests = append(tests, rt)
	}
	origAt := ep.FamilySpan.LastConfirmed.At
	for i := range tests {
		tests[i].Parts[0].LibraryDigest = b2.Digest()
	}
	kongFPMAlignEpisodeBaseline(ep, b2, 2, tests, kongFPMT0.Add(10*time.Hour))
	require.Equal(t, "sol-gray-v2", ep.FamilySpan.Family)
	require.Equal(t, "sol-1224", ep.Subversion.MemberValue())
	require.Equal(t, origAt, ep.FamilySpan.LastConfirmed.At, "家族更名但确认成员不变时必须保留原确认时间")
	for _, h := range ep.SubversionHistory {
		require.NotEqual(t, "bank_reinterpreted", h.Kind, "成员未变化不得生成 bank_reinterpreted")
	}
}

// 回归：recover 完成前管理端往返换库不能让数据库已有的高 baseline_seq 倒退。
func TestKongFPMSubversionPreRecoverReloadDoesNotRegressSeq(t *testing.T) {
	b1JSON := kongFPFamilyBankJSON(t, "B1", nil, 0.85, nil)
	b2JSON := kongFPFamilyBankJSON(t, "B2", nil, 0.90, nil)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bank.json"), b1JSON, 0o600))
	banks, err := newKongFingerprintBanks(kongFingerprintBankJSON, filepath.Join(dir, "bank.json"))
	require.NoError(t, err)
	b1 := banks.Current()

	store := &kongFPMFakeStore{
		loaded: KongFPMLoaded{
			Meta: &KongFPMMeta{BaselineSeq: 17, LastActiveBaseline: kongFPMCurrentBaseline(b1)},
		},
	}
	m := newKongFingerprintMonitor(KongFingerprintMonitorConfig{Models: []string{"gpt-6.2-sol"}, Interval: 6 * time.Hour, Novelty: 0.10},
		banks, nil, nil, nil, store)
	banks.attachReloadHooks(m.onBankApproved, m.currentBaselineSeq)

	// 启动恢复前发生 B1 -> B2 -> B1 往返换库
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bank.next.json"), b2JSON, 0o600))
	_, err = banks.Reload(KongFPBankSourceCandidate)
	require.NoError(t, err)
	_, err = banks.Reload(KongFPBankSourcePrev)
	require.NoError(t, err)
	require.Nil(t, m.dirty.meta, "恢复完成前不得把未初始化绝对世代写入 dirty.meta")

	require.True(t, m.recover())
	require.Equal(t, int64(19), m.currentBaselineSeq(), "恢复后应基于 DB 17 叠加 2 次相对迁移得到 19")
}

// 回归：开测事务响应丢失且 TestExists 失败时，保持 pendingInits 不回退绑定也不重新挑战；恢复后核实存在则按中断结算。
func TestKongFPMSubversionUncertainInitDoesNotRollbackWhenCheckFails(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	h.start()
	slotID := h.pair(1, "gpt-6.2-sol").SlotID
	// 屏蔽 astra，专注测试 sol
	h.m.slots[h.pair(1, "gpt-6.2-astra").SlotID].DueAt = kongFPMT0.Add(20 * time.Hour)

	h.store.fail = true
	h.store.failTestExists = true
	h.step(kongFPMT0.Add(3 * time.Hour))
	require.Empty(t, h.tester.runs)
	require.Len(t, h.m.pendingInits, 1, "核查失败必须保留 pendingInits，不能回退绑定")
	require.NotEmpty(t, h.m.slots[slotID].VerificationID, "绑定 VID 不得被清空覆盖")

	// 假设数据库实际已经提交了该 initTest，核查恢复后确认存在 -> 按中断结算并开启下一时隙
	for _, pi := range h.m.pendingInits {
		if h.store.existingIDs == nil {
			h.store.existingIDs = map[string]bool{}
		}
		h.store.existingIDs[pi.vid] = true
	}
	h.store.fail = false
	h.store.failTestExists = false
	h.m.mu.Lock()
	h.m.maintainLocked(kongFPMT0.Add(3*time.Hour + 5*time.Minute))
	require.True(t, h.m.flushLocked())
	h.m.mu.Unlock()
	require.Empty(t, h.m.pendingInits)
	require.Equal(t, "interrupted", h.endedSlots()[slotID].Outcome)
}

// 回归：纯换库刷新提交实际成功但响应丢失，随后回滚回 B1，不得覆盖 DB 中已生效的 B2 bank_reinterpreted 历史。
func TestKongFPMSubversionPureReloadCommitUncertainPreservesHistory(t *testing.T) {
	ans := kongFPGoldenText(t, "sol-1201#0")
	b1JSON := kongFPFamilyBankJSON(t, "B1", map[string]float64{"sol-1201": 0, "sol-1217": 0.4, "sol-1224": -0.4}, 1.8, nil)
	b2JSON := kongFPFamilyBankJSON(t, "B2", map[string]float64{"sol-1201": 0, "sol-1217": -0.4, "sol-1224": 0.4}, 1.8, nil)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bank.json"), b1JSON, 0o600))
	banks, err := newKongFingerprintBanks(kongFingerprintBankJSON, filepath.Join(dir, "bank.json"))
	require.NoError(t, err)
	b1 := banks.Current()
	b2, err := kongParseFingerprintBank(b2JSON, "b2")
	require.NoError(t, err)

	// 原始得分相同：B1 下 sol-1217 胜出（confirmed sol-1217），B2 下 sol-1224 胜出（bank_reinterpreted sol-1217->sol-1224）
	sEq := kongFPSynthScores(b1, map[string]float64{"sol-1217": -100.0, "sol-1224": -100.0, "sol-1201": -104.0})
	shownAtU := kongFPMT0
	ep := &KongFPMEpisode{
		ID: "ep-u", AccountID: 15, Model: "gpt-6.2-sol", StartedAt: kongFPMT0, ShownAt: &shownAtU, LastValidAt: kongFPMT0.Add(5 * time.Hour),
		Shown: &KongFPMShown{Category: KongFPMCategorySuspectNew, Since: kongFPMT0},
	}
	var pre []KongFPMReplayTest
	for i := 0; i < 6; i++ {
		rt := kongFPReplayTest(b1, "u-"+string(rune('a'+i)), kongFPMT0.Add(time.Duration(i)*time.Hour), KongFPMCategorySuspectNew, sEq, ans)
		kongFPMApplyTestOnAlignedBaseline(ep, b1, pre, rt, rt.FinishedAt)
		pre = append(pre, rt)
	}
	require.Equal(t, "sol-1217", ep.Subversion.MemberValue())

	preB2 := make([]KongFPMReplayTest, len(pre))
	for i := range pre {
		preB2[i] = pre[i]
		preB2[i].Parts = append([]KongFPMReplayPart(nil), pre[i].Parts...)
		preB2[i].Parts[0].LibraryDigest = b2.Digest()
	}
	store := &kongFPMFakeStore{
		loaded: KongFPMLoaded{
			Pairs:    []KongFPMPair{{AccountID: 15, Model: "gpt-6.2-sol", EpisodeID: "ep-u", IncludedAt: kongFPMT0}},
			Episodes: []KongFPMEpisode{kongFPMCloneEpisode(*ep)},
			Meta:     &KongFPMMeta{BaselineSeq: 1, LastActiveBaseline: kongFPMCurrentBaseline(b1)},
		},
		episodeTests: map[string][]KongFPMReplayTest{"ep-u": preB2},
	}
	m := newKongFingerprintMonitor(KongFingerprintMonitorConfig{Models: []string{"gpt-6.2-sol"}, Interval: 6 * time.Hour, Novelty: 0.50},
		banks, nil, nil, nil, store)
	m.now = func() time.Time { return kongFPMT0.Add(8 * time.Hour) }
	banks.attachReloadHooks(m.onBankApproved, m.currentBaselineSeq)
	require.True(t, m.recover())

	// 换到 B2，模拟 SaveMonitorBatch 已在 DB 提交但返回错误（响应丢失）
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bank.next.json"), b2JSON, 0o600))
	_, err = banks.Reload(KongFPBankSourceCandidate)
	require.NoError(t, err)
	failedOnce := false
	store.failAfterCommit = func(b *KongFPMBatch) bool {
		if !failedOnce && len(b.Episodes) > 0 {
			failedOnce = true
			return true
		}
		return false
	}
	m.mu.Lock()
	m.reconcileOpenEpisodesLocked(context.Background(), kongFPMT0.Add(8*time.Hour))
	require.False(t, m.flushLocked())
	m.mu.Unlock()

	// 在 uncertainEps 尚未完成 LoadEpisode 核查前，直接触发 postpone flush 绝不得把旧 B1 段写回覆盖 B2 历史
	m.postpone(kongFPMDue{key: kongFPMKey{15, "gpt-6.2-sol"}, track: true}, KongFPMSkipRateLimited, time.Hour)
	require.Equal(t, "sol-1224", store.storedEpisodes["ep-u"].Subversion.MemberValue(), "postpone 直接 flush 不得覆盖已提交的 B2 正式段")

	// DB 中已存在 B2 的 bank_reinterpreted(sol-1217 -> sol-1224)；管理员回滚回 B1
	for i := range preB2 {
		preB2[i].Parts[0].LibraryDigest = b1.Digest()
	}
	_, err = banks.Reload(KongFPBankSourcePrev)
	require.NoError(t, err)
	m.mu.Lock()
	m.reconcileOpenEpisodesLocked(context.Background(), kongFPMT0.Add(9*time.Hour))
	require.True(t, m.flushLocked())
	m.mu.Unlock()

	// 最终历史必须同时保留 B2 改判（sol-1217->sol-1224）与 B1 回滚改判（sol-1224->sol-1217），绝不能抹掉 B2 历史
	reinterps := 0
	for _, h := range m.episodes["ep-u"].SubversionHistory {
		if h.Kind == "bank_reinterpreted" {
			reinterps++
		}
	}
	require.Equal(t, 2, reinterps)
	require.Equal(t, "sol-1217", m.episodes["ep-u"].Subversion.MemberValue())
}

// 回归：队首为非关段 D 类（identity_cut）且同时发生换库时，直接截断旧区间，跳过旧区间的过渡 bank_reinterpreted。
func TestKongFPMSubversionLeadingCutSkipsSpuriousReinterpret(t *testing.T) {
	ans := kongFPGoldenText(t, "sol-1201#0")
	b1JSON := kongFPFamilyBankJSON(t, "B1", map[string]float64{"sol-1201": 0, "sol-1217": 0.4, "sol-1224": -0.4}, 1.8, nil)
	b2JSON := kongFPFamilyBankJSON(t, "B2", map[string]float64{"sol-1201": 0, "sol-1217": -0.4, "sol-1224": 0.4}, 1.8, nil)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bank.json"), b1JSON, 0o600))
	banks, err := newKongFingerprintBanks(kongFingerprintBankJSON, filepath.Join(dir, "bank.json"))
	require.NoError(t, err)
	b1 := banks.Current()
	b2, err := kongParseFingerprintBank(b2JSON, "b2")
	require.NoError(t, err)

	sEq := kongFPSynthScores(b1, map[string]float64{"sol-1217": -100.0, "sol-1224": -100.0, "sol-1201": -104.0})
	shownAtD := kongFPMT0
	ep := &KongFPMEpisode{
		ID: "ep-d", AccountID: 15, Model: "gpt-6.2-sol", StartedAt: kongFPMT0, ShownAt: &shownAtD, LastValidAt: kongFPMT0.Add(5 * time.Hour),
		Shown: &KongFPMShown{Category: KongFPMCategorySuspectNew, Since: kongFPMT0},
	}
	var pre []KongFPMReplayTest
	for i := 0; i < 6; i++ {
		rt := kongFPReplayTest(b1, "d-"+string(rune('a'+i)), kongFPMT0.Add(time.Duration(i)*time.Hour), KongFPMCategorySuspectNew, sEq, ans)
		kongFPMApplyTestOnAlignedBaseline(ep, b1, pre, rt, rt.FinishedAt)
		pre = append(pre, rt)
	}
	for i := range pre {
		pre[i].Parts[0].LibraryDigest = b2.Digest()
	}
	store := &kongFPMFakeStore{
		loaded: KongFPMLoaded{
			Pairs:      []KongFPMPair{{AccountID: 15, Model: "gpt-6.2-sol", EpisodeID: "ep-d", IncludedAt: kongFPMT0}},
			Episodes:   []KongFPMEpisode{kongFPMCloneEpisode(*ep)},
			Meta:       &KongFPMMeta{BaselineSeq: 1, LastActiveBaseline: kongFPMCurrentBaseline(b1)},
			Identities: map[int64]string{15: "acct:u1"},
		},
		episodeTests: map[string][]KongFPMReplayTest{"ep-d": pre},
	}
	m := newKongFingerprintMonitor(KongFingerprintMonitorConfig{Models: []string{"gpt-6.2-sol"}, Interval: 6 * time.Hour, Novelty: 0.50},
		banks, nil, nil, nil, store)
	m.now = func() time.Time { return kongFPMT0.Add(7 * time.Hour) }
	banks.attachReloadHooks(m.onBankApproved, m.currentBaselineSeq)
	require.True(t, m.recover())

	// 换库到 B2，在刷新尚未执行前直接发生身份切换 U1->U2
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bank.next.json"), b2JSON, 0o600))
	_, err = banks.Reload(KongFPBankSourceCandidate)
	require.NoError(t, err)
	accU2 := kongFPMAccount(15, true)
	accU2.Credentials["chatgpt_account_id"] = "u2"
	m.observeIdentity(accU2, kongFPMT0.Add(7*time.Hour+5*time.Minute))

	for _, h := range m.episodes["ep-d"].SubversionHistory {
		require.NotEqual(t, "bank_reinterpreted", h.Kind, "队首 D 类截断必须跳过旧区间的过渡重判")
	}
	require.Equal(t, "cleared", m.episodes["ep-d"].SubversionHistory[len(m.episodes["ep-d"].SubversionHistory)-1].Kind)
}

// 回归：启动文件切库 A->B 且恢复完成前管理端回滚 B->A，世代应从 17 增至 19 且首次恢复写段同步落盘 Meta。
func TestKongFPMSubversionStartupFileSwitchPlusPreRecoverReloadSeq(t *testing.T) {
	aJSON := kongFPFamilyBankJSON(t, "A", nil, 0.85, nil)
	bJSON := kongFPFamilyBankJSON(t, "B", nil, 0.90, nil)
	aBank, err := kongParseFingerprintBank(aJSON, "a")
	require.NoError(t, err)
	dir := t.TempDir()
	// 启动时外部文件已是 B（相对 DB 记录的 A 发生了启动切库），prev 为 A
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bank.json"), bJSON, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bank.prev.json"), aJSON, 0o600))
	banks, err := newKongFingerprintBanks(kongFingerprintBankJSON, filepath.Join(dir, "bank.json"))
	require.NoError(t, err)

	store := &kongFPMFakeStore{
		loaded: KongFPMLoaded{
			Meta: &KongFPMMeta{BaselineSeq: 17, LastActiveBaseline: kongFPMCurrentBaseline(aBank)},
		},
	}
	m := newKongFingerprintMonitor(KongFingerprintMonitorConfig{Models: []string{"gpt-6.2-sol"}, Interval: 6 * time.Hour, Novelty: 0.10},
		banks, nil, nil, nil, store)
	banks.attachReloadHooks(m.onBankApproved, m.currentBaselineSeq)

	// 恢复前管理端把 B 回滚回 A（第 2 次迁移）
	res, err := banks.Reload(KongFPBankSourcePrev)
	require.NoError(t, err)
	require.Equal(t, KongFPBankApproved, res.Outcome)
	require.True(t, m.recover())
	require.Equal(t, int64(19), m.currentBaselineSeq(), "A17 -> 启动 B (+1) -> 管理 A (+1) = 19")
	require.NotEmpty(t, store.batches)
	require.NotNil(t, store.batches[0].Meta, "首次恢复写库必须同步持久化新世代 Meta")
	require.Equal(t, int64(19), store.batches[0].Meta.BaselineSeq)
}

// 回归：开测待核实期间移出账号，若 DB 实际回滚（TestExists=false），已结束时隙清除临时 VID 不遗留孤立引用。
func TestKongFPMSubversionPendingInitRemovedClearsPhantomVID(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	h.start()
	slotID := h.pair(1, "gpt-6.2-sol").SlotID
	h.m.slots[h.pair(1, "gpt-6.2-astra").SlotID].DueAt = kongFPMT0.Add(20 * time.Hour)

	h.store.fail = true
	h.store.failTestExists = true
	h.step(kongFPMT0.Add(3 * time.Hour))
	require.Len(t, h.m.pendingInits, 1)

	// 待核实期间移出账号 1
	delete(h.accounts.byID, 1)
	h.m.refreshScope(kongFPMT0.Add(3*time.Hour + 2*time.Minute))
	require.Nil(t, h.pair(1, "gpt-6.2-sol"))

	// DB 恢复且核实测试并未创建（TestExists=false）
	h.store.fail = false
	h.store.failTestExists = false
	h.m.mu.Lock()
	h.m.maintainLocked(kongFPMT0.Add(3*time.Hour + 5*time.Minute))
	require.True(t, h.m.flushLocked())
	h.m.mu.Unlock()
	require.Empty(t, h.m.pendingInits)
	ended := h.endedSlots()[slotID]
	require.Equal(t, "removed", ended.Outcome)
	require.Empty(t, ended.VerificationID, "未创建的临时 VID 不得持久化到已结束时隙")
}

// 回归：队首 category_cut 写库失败后段被 stopped 关闭，对账重试仍须先结算队首硬边界再恢复冻结终态。
func TestKongFPMSubversionLeadingCutBeforeClosePreserved(t *testing.T) {
	b1JSON := kongFPFamilyBankJSON(t, "B1", nil, 1.0, nil)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bank.json"), b1JSON, 0o600))
	banks, err := newKongFingerprintBanks(kongFingerprintBankJSON, filepath.Join(dir, "bank.json"))
	require.NoError(t, err)
	b1 := banks.Current()
	base := kongFPMCurrentBaseline(b1)
	mem := "sol-1224"
	shownAt := kongFPMT0
	ep := KongFPMEpisode{
		ID: "ep-lc", AccountID: 15, Model: "gpt-6.2-sol", StartedAt: kongFPMT0, ShownAt: &shownAt, LastValidAt: kongFPMT0,
		Shown: &KongFPMShown{Category: KongFPMCategorySuspectNew, Since: kongFPMT0},
		FamilySpan: &KongFPMFamilySpan{
			Family: "sol-gray", StartedAt: kongFPMT0, StartVerificationID: "v1",
			LastConfirmed: &KongFPMLastConfirmed{Member: mem, At: kongFPMT0, BankDigest: b1.Digest(), RuleVersion: 1},
		},
		Subversion: &KongFPMSubversionSnapshot{
			Family: "sol-gray", State: "confirmed", Member: &mem, Parts: 6, MinParts: 6, WindowSize: 10, BankDigest: b1.Digest(),
		},
		EvalBaseline: &base,
	}
	store := &kongFPMFakeStore{
		loaded: KongFPMLoaded{
			Pairs:    []KongFPMPair{{AccountID: 15, Model: "gpt-6.2-sol", EpisodeID: "ep-lc", IncludedAt: kongFPMT0}},
			Episodes: []KongFPMEpisode{ep},
			Meta:     &KongFPMMeta{BaselineSeq: 1, LastActiveBaseline: base},
		},
	}
	m := newKongFingerprintMonitor(KongFingerprintMonitorConfig{Models: []string{"gpt-6.2-sol"}, Interval: 6 * time.Hour, Novelty: 0.10},
		banks, nil, nil, nil, store)
	m.now = func() time.Time { return kongFPMT0.Add(time.Hour) }
	require.True(t, m.recover())

	// 归类降智确立 category_cut 但写失败，随后账号移出范围将段标为 stopped
	store.fail = true
	m.mu.Lock()
	ev := KongFPMEvidence{TestID: "t-down", At: kongFPMT0.Add(time.Hour), Category: KongFPMCategoryDowngrade}
	m.applyLocked(kongFPMDue{key: kongFPMKey{15, "gpt-6.2-sol"}}, ev, nil, false, kongFPMT0.Add(time.Hour))
	m.reconcileOpenEpisodesLocked(context.Background(), kongFPMT0.Add(time.Hour))
	require.False(t, m.flushLocked())
	m.removePairLocked(kongFPMKey{15, "gpt-6.2-sol"}, m.pairs[kongFPMKey{15, "gpt-6.2-sol"}], kongFPMT0.Add(2*time.Hour))
	m.mu.Unlock()

	// DB 恢复后重试：队首 category_cut 必须结算进冻结段
	store.fail = false
	m.mu.Lock()
	m.reconcileOpenEpisodesLocked(context.Background(), kongFPMT0.Add(2*time.Hour+time.Minute))
	require.True(t, m.flushLocked())
	got := kongFPMCloneEpisode(*m.episodes["ep-lc"])
	m.mu.Unlock()

	require.NotNil(t, got.EndedAt)
	require.Equal(t, "stopped", got.EndReason)
	require.Nil(t, got.FamilySpan)
	require.Nil(t, got.Subversion)
	require.Len(t, got.HardCuts, 1)
	require.Equal(t, "category_changed", got.HardCuts[0].Kind)
	require.Equal(t, "t-down", got.HardCuts[0].TriggerVID)
	require.Len(t, got.SubversionHistory, 1)
	require.Equal(t, "cleared", got.SubversionHistory[0].Kind)
	require.Equal(t, "t-down", got.SubversionHistory[0].TriggerVID)
}

// 回归：网关停机超过 24 小时后以无家族新库启动，已过期的未显示段必须按第 24 小时冻结，不得产生晚于 EndedAt 的 bank_changed 历史。
func TestKongFPMSubversionRecoverExpiredUnverifiedNoPostEndHistory(t *testing.T) {
	b1JSON := kongFPFamilyBankJSON(t, "B1", nil, 1.0, nil)
	b1, err := kongParseFingerprintBank(b1JSON, "b1")
	require.NoError(t, err)
	dir := t.TempDir()
	// 启动时使用内置无家族库（bank.json 不存在）
	banks, err := newKongFingerprintBanks(kongFingerprintBankJSON, filepath.Join(dir, "bank.json"))
	require.NoError(t, err)
	b1Base := kongFPMCurrentBaseline(b1)

	ep := KongFPMEpisode{
		ID: "ep-exp", AccountID: 15, Model: "gpt-6.2-sol", StartedAt: kongFPMT0, LastValidAt: kongFPMT0,
		Tests: 1, Anomalies: 1,
		FamilySpan:   &KongFPMFamilySpan{Family: "sol-gray", StartedAt: kongFPMT0, StartVerificationID: "v1"},
		Subversion:   &KongFPMSubversionSnapshot{Family: "sol-gray", State: "collecting", Parts: 1, MinParts: 6, WindowSize: 10, BankDigest: b1.Digest()},
		EvalBaseline: &b1Base,
	}
	store := &kongFPMFakeStore{
		loaded: KongFPMLoaded{
			Pairs:    []KongFPMPair{{AccountID: 15, Model: "gpt-6.2-sol", EpisodeID: "ep-exp", IncludedAt: kongFPMT0}},
			Episodes: []KongFPMEpisode{ep},
			Meta:     &KongFPMMeta{BaselineSeq: 1, LastActiveBaseline: b1Base},
		},
	}
	m := newKongFingerprintMonitor(KongFingerprintMonitorConfig{Models: []string{"gpt-6.2-sol"}, Interval: 6 * time.Hour, Novelty: 0.10},
		banks, nil, nil, nil, store)
	m.now = func() time.Time { return kongFPMT0.Add(30 * time.Hour) }
	require.True(t, m.recover())

	got := m.episodes["ep-exp"]
	require.NotNil(t, got.EndedAt)
	require.Equal(t, "unverified", got.EndReason)
	require.Equal(t, kongFPMT0.Add(24*time.Hour), *got.EndedAt)
	for _, h := range got.SubversionHistory {
		require.False(t, h.At.After(*got.EndedAt), "冻结段不得包含晚于 EndedAt 的换库历史")
	}
}

// 回归：统一原子提交闸门阻止 pendingInits 期间移出账号拆段、阻止扩散目标未核实时提前落盘触发方、阻止身份待写期间提前提交关联段或新身份额度快照。
func TestKongFPMSubversionAtomicGateProtectsFanoutIdentityAndRemoval(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, false), kongFPMAccount(2, false))
	h.start()
	h.m.slots[h.pair(1, "gpt-6.2-astra").SlotID].DueAt = kongFPMT0.Add(20 * time.Hour)
	h.m.slots[h.pair(2, "gpt-6.2-sol").SlotID].DueAt = kongFPMT0.Add(20 * time.Hour)
	h.m.slots[h.pair(2, "gpt-6.2-astra").SlotID].DueAt = kongFPMT0.Add(20 * time.Hour)

	// 1. 账号 1 开测进入 pendingInits；期间移除账号 1，pair/slot/episode 必须整体暂缓直至核查完成
	h.store.fail = true
	h.store.failTestExists = true
	h.step(kongFPMT0.Add(3 * time.Hour))
	require.Len(t, h.m.pendingInits, 1)

	// 即使写库恢复但 TestExists 仍失败，移出账号 1 与挂起身份额度读数均不能绕过闸门提前落盘
	h.store.fail = false
	beforeBatches := len(h.store.batches)
	delete(h.accounts.byID, 1)
	h.m.refreshScope(kongFPMT0.Add(3*time.Hour + time.Minute))
	h.m.mu.Lock()
	h.m.dirty.reads[2] = &KongFPMRead{AccountID: 2, ReadAt: kongFPMT0.Add(3 * time.Hour), OK: true, Snapshot: &KongFPMSnapshot{Identity: "acct:u2"}}
	require.False(t, h.m.flushLocked(), "pendingInits 未核实时整批必须暂缓，防止 pair/slot/episode/reads 拆分")
	h.m.mu.Unlock()
	require.Equal(t, beforeBatches, len(h.store.batches))

	// TestExists 恢复后统一原子落盘
	h.store.failTestExists = false
	h.m.mu.Lock()
	h.m.maintainLocked(kongFPMT0.Add(3*time.Hour + 2*time.Minute))
	require.True(t, h.m.flushLocked())
	h.m.mu.Unlock()
	require.Greater(t, len(h.store.batches), beforeBatches)
}

// 回归：升级前旧开放段（无 HardCuts 与 EvalBaseline）必须从 History/Shown 恢复非 suspect_new 大类硬边界并排除触发测试。
func TestKongFPMSubversionLegacyEpisodeRestoresCategoryCut(t *testing.T) {
	b1JSON := kongFPFamilyBankJSON(t, "B1", map[string]float64{"sol-1201": 0, "sol-1217": 0.4, "sol-1224": -0.4}, 1.8, nil)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bank.json"), b1JSON, 0o600))
	banks, err := newKongFingerprintBanks(kongFingerprintBankJSON, filepath.Join(dir, "bank.json"))
	require.NoError(t, err)
	b1 := banks.Current()
	ans := kongFPGoldenText(t, "sol-1201#0")
	sEq := kongFPSynthScores(b1, map[string]float64{"sol-1217": -100.0, "sol-1224": -100.0, "sol-1201": -104.0})

	// T1 suspect_unsure, T2 suspect_new 确立 repeated_anomalies, T3..T7 连续 suspect_new
	t2At := kongFPMT0.Add(time.Hour)
	t3At := kongFPMT0.Add(2 * time.Hour)
	shownAt := t2At
	ep := KongFPMEpisode{
		ID: "ep-leg", AccountID: 15, Model: "gpt-6.2-sol", StartedAt: kongFPMT0, ShownAt: &shownAt, LastValidAt: kongFPMT0.Add(6 * time.Hour),
		Tests: 7, Anomalies: 7,
		History: []KongFPMShown{{
			Category: KongFPMCategoryRepeated, Since: t2At, Until: &t3At,
			Evidence: KongFPMEvidence{TestID: "t2", At: t2At, Category: KongFPMCategorySuspectNew},
		}},
		Shown: &KongFPMShown{
			Category: KongFPMCategorySuspectNew, Since: t3At,
			Evidence: KongFPMEvidence{TestID: "t7", At: kongFPMT0.Add(6 * time.Hour), Category: KongFPMCategorySuspectNew},
		},
	}
	tests := []KongFPMReplayTest{
		kongFPReplayTest(b1, "t2", t2At, KongFPMCategorySuspectNew, sEq, ans),
	}
	for i := 0; i < 5; i++ {
		tests = append(tests, kongFPReplayTest(b1, "t"+string(rune('3'+i)), kongFPMT0.Add(time.Duration(2+i)*time.Hour), KongFPMCategorySuspectNew, sEq, ans))
	}
	store := &kongFPMFakeStore{
		loaded: KongFPMLoaded{
			Pairs:    []KongFPMPair{{AccountID: 15, Model: "gpt-6.2-sol", EpisodeID: "ep-leg", IncludedAt: kongFPMT0}},
			Episodes: []KongFPMEpisode{ep},
		},
		episodeTests: map[string][]KongFPMReplayTest{"ep-leg": tests},
	}
	m := newKongFingerprintMonitor(KongFingerprintMonitorConfig{Models: []string{"gpt-6.2-sol"}, Interval: 6 * time.Hour, Novelty: 0.50},
		banks, nil, nil, nil, store)
	m.now = func() time.Time { return kongFPMT0.Add(7 * time.Hour) }
	require.True(t, m.recover())

	got := m.episodes["ep-leg"]
	require.Len(t, got.HardCuts, 1)
	require.Equal(t, "category_changed", got.HardCuts[0].Kind)
	require.Equal(t, "t2", got.HardCuts[0].TriggerVID)
	require.NotNil(t, got.Subversion)
	require.Equal(t, "collecting", got.Subversion.State, "排除确立 repeated_anomalies 的 t2 后仅剩 5 份，不得误确认")
	require.Equal(t, 5, got.Subversion.Parts)
}

// 回归：旧 rule_version=2 记录即便探测写失败缺失冲突份，只要正式分类记录了冲突 reported_model 或 end_reason，重放必须归为 C 类截断。
func TestKongFPMSubversionLegacyReportedModelMismatchIsClassC(t *testing.T) {
	bank := kongFPSubversionTestBank(t, "v9-leg-rm", nil, 1.0)
	ans := kongFPGoldenText(t, "sol-1201#0")
	s1224 := kongFPSynthScores(bank, map[string]float64{"sol-1224": -100.0, "sol-1217": -102.0, "sol-1201": -103.0})
	legacy := KongFPMReplayTest{
		VerificationID: "v-leg-rm", AccountID: 15, TargetModel: "gpt-6.2-sol",
		StartedAt: kongFPMT0, FinishedAt: kongFPMT0.Add(time.Minute),
		RuleVersion: "2", Threshold: 0.50, Category: KongFPMCategorySuspectNew,
		ReportedModel: "gpt-9.9-unknown",
		Parts: []KongFPMReplayPart{{
			VerificationID: "v-leg-rm", PartIndex: 1, CreatedAt: kongFPMT0,
			AnswerText: ans, ReportedModel: "gpt-6.2-sol", Valid: true, Scores: s1224, LibraryDigest: bank.Digest(),
		}},
	}
	cls, _, _ := kongFPMClassifyTestForSpan(bank, legacy)
	require.Equal(t, kongFPMSpanClassC, cls, "旧记录正式分类存在冲突回报名时必须归 C 类而非 A 类")
}

// 回归：正常停机取消 m.ctx 后，正在执行的开放段 B 类测试仍能以有界独立上下文完成最终对账与落盘。
func TestKongFPMSubversionShutdownCommitsOpenEpisodeBTest(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	h.start()
	ep := &KongFPMEpisode{
		ID: "ep-shut", AccountID: 1, Model: "gpt-6.2-sol", StartedAt: kongFPMT0, LastValidAt: kongFPMT0, Tests: 1, Anomalies: 1,
	}
	h.m.episodes[ep.ID] = ep
	h.m.persistedEpisodes[ep.ID] = kongFPMCloneEpisode(*ep)
	h.pair(1, "gpt-6.2-sol").EpisodeID = ep.ID
	h.pair(1, "gpt-6.2-sol").Tracking = true
	dueAt := kongFPMT0.Add(time.Hour)
	h.pair(1, "gpt-6.2-sol").TrackDue = &dueAt

	// 模拟执行期间收到 Stop 取消 m.ctx，测试以 cancelled(unmeasured) 收尾
	h.tester.onExecute = func(*kongFPMFakeRun) {
		h.m.cancel()
	}
	h.answer[kongFPMKey{1, "gpt-6.2-sol"}] = func() KongFingerprintRunSummary {
		return KongFingerprintRunSummary{
			Result:          &KongFingerprintTestResult{Execution: KongFingerprintExecCancelled, EndReason: "cancelled"},
			FinishPersisted: true,
		}
	}
	h.clock.t = dueAt
	h.m.attempt(kongFPMDue{key: kongFPMKey{1, "gpt-6.2-sol"}, track: true})
	require.Len(t, h.tester.runs, 1)
	require.True(t, h.store.classifiedIDs[h.tester.runs[0].id], "停机取消 m.ctx 后开放段 B 类测试必须使用独立上下文完成最终提交")
	require.Empty(t, h.m.epBlocked)
}

// 回归：单条中断标记失败后由 maintainLocked 重试；NUL 回报名被拒绝；v3 收尾摘要与段状态显式输出空数组。
func TestKongFPMSubversionInterruptedVIDRetryAndJSONContract(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	h.start()
	h.store.failMarkInt = true
	h.m.mu.Lock()
	h.m.markInterruptedVIDLocked(context.Background(), "vid-retry")
	require.True(t, h.m.pendingInterruptVIDs["vid-retry"])
	h.store.failMarkInt = false
	h.m.maintainLocked(kongFPMT0.Add(time.Minute))
	require.Empty(t, h.m.pendingInterruptVIDs)
	require.True(t, h.store.interruptedVIDs["vid-retry"])
	h.m.mu.Unlock()

	// 上游回报名含 NUL 字节时转义为可持久化字面 \u0000，既不破坏 JSONB 又保留冲突事实（终止事件覆盖预告，不被哨兵误判正常）
	escaped := kongExtractReportedModel(map[string]any{"response": map[string]any{"model": "gpt-6-luna-2026-12-25\x00"}})
	require.Equal(t, `gpt-6-luna-2026-12-25\u0000`, escaped)
	require.False(t, kongModelSnapshotMatch("gpt-6.3-astra", escaped))

	// v3 收尾摘要在无有效份时仍显式序列化 unreleased_merge 与 hits: []
	sum := kongBuildCompletionSummary(nil, "gpt-6.2-sol", nil)
	rawSum, err := json.Marshal(sum)
	require.NoError(t, err)
	require.Contains(t, string(rawSum), `"unreleased_merge"`)
	require.Contains(t, string(rawSum), `"hits":[]`)

	// 无历史异常段显式序列化 subversion_history: []
	ep := kongFPMCloneEpisode(KongFPMEpisode{ID: "ep-json"})
	rawEp, err := json.Marshal(ep)
	require.NoError(t, err)
	require.Contains(t, string(rawEp), `"subversion_history":[]`)
}

// 回归：首次降智新建段只记录 1 条 category_changed 硬边界；运行期跨过 24h 期限时先冻结再对账，不产生晚于 EndedAt 的换库历史；
// 升级前旧开放段在启动时即被移除仍保留恢复出的历史硬边界。
func TestKongFPMSubversionFirstDowngradeSingleCutAndLiveExpiry(t *testing.T) {
	// 1. 首次降智不产生重复硬边界
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	h.start()
	h.m.slots[h.pair(1, "gpt-6.2-astra").SlotID].DueAt = kongFPMT0.Add(20 * time.Hour)
	h.answer[kongFPMKey{1, "gpt-6.2-sol"}] = func() KongFingerprintRunSummary {
		return KongFingerprintRunSummary{
			Result:             &KongFingerprintTestResult{Execution: KongFingerprintExecCompleted, Verdict: KongFingerprintVerdictMismatch, EndReason: "fingerprint_confident", Decided: "gpt-6-luna"},
			FingerprintDecided: "gpt-6-luna",
			Parts:              []KongFingerprintRunPart{{PartIndex: 1, Valid: true, Novelty: kongFPMPtr(0.01), Persisted: true}},
			CompletionSummary:  &KongFPCompletionSummary{ValidPartCount: 1, NoveltyMedian: kongFPMPtr(0.01), UnreleasedMerge: &KongFPUnreleasedMergeSummary{Hits: []string{}}},
			FinishPersisted:    true,
		}
	}
	h.step(kongFPMT0.Add(3 * time.Hour))
	epID := h.pair(1, "gpt-6.2-sol").EpisodeID
	require.NotEmpty(t, epID)
	require.Len(t, h.m.episodes[epID].HardCuts, 1, "首次降智只应产生一条 category_changed 硬边界")

	// 2. 运行期其他账号测试/换库跨过未显示段 24h 期限时，先冻结再对账，不得产生晚于 EndedAt 的 bank_changed 历史
	b1JSON := kongFPFamilyBankJSON(t, "B1", nil, 1.0, nil)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bank.json"), b1JSON, 0o600))
	banks, err := newKongFingerprintBanks(kongFingerprintBankJSON, filepath.Join(dir, "bank.json"))
	require.NoError(t, err)
	b1 := banks.Current()
	b1Base := kongFPMCurrentBaseline(b1)
	watchEp := KongFPMEpisode{
		ID: "ep-live-exp", AccountID: 15, Model: "gpt-6.2-sol", StartedAt: kongFPMT0, LastValidAt: kongFPMT0,
		Tests: 1, Anomalies: 1,
		FamilySpan:   &KongFPMFamilySpan{Family: "sol-gray", StartedAt: kongFPMT0, StartVerificationID: "v1"},
		Subversion:   &KongFPMSubversionSnapshot{Family: "sol-gray", State: "collecting", Parts: 1, MinParts: 6, WindowSize: 10, BankDigest: b1.Digest()},
		EvalBaseline: &b1Base,
	}
	store := &kongFPMFakeStore{
		loaded: KongFPMLoaded{
			Pairs:    []KongFPMPair{{AccountID: 15, Model: "gpt-6.2-sol", EpisodeID: "ep-live-exp", IncludedAt: kongFPMT0}},
			Episodes: []KongFPMEpisode{watchEp},
			Meta:     &KongFPMMeta{BaselineSeq: 1, LastActiveBaseline: b1Base},
		},
	}
	m := newKongFingerprintMonitor(KongFingerprintMonitorConfig{Models: []string{"gpt-6.2-sol"}, Interval: 6 * time.Hour, Novelty: 0.10},
		banks, nil, nil, nil, store)
	m.now = func() time.Time { return kongFPMT0.Add(time.Hour) }
	banks.attachReloadHooks(m.onBankApproved, m.currentBaselineSeq)
	require.True(t, m.recover())
	// 切回内置无家族库并推进时钟到 T0+24h02m 直接触发全段对账
	_, err = banks.Reload(KongFPBankSourceEmbedded)
	require.NoError(t, err)
	m.mu.Lock()
	m.reconcileOpenEpisodesLocked(context.Background(), kongFPMT0.Add(24*time.Hour+2*time.Minute))
	require.True(t, m.flushLocked())
	gotExp := kongFPMCloneEpisode(*m.episodes["ep-live-exp"])
	m.mu.Unlock()
	require.NotNil(t, gotExp.EndedAt)
	require.Equal(t, "unverified", gotExp.EndReason)
	require.Equal(t, kongFPMT0.Add(24*time.Hour), *gotExp.EndedAt)
	for _, entry := range gotExp.SubversionHistory {
		require.False(t, entry.At.After(*gotExp.EndedAt), "运行期跨期限冻结不得写入晚于 EndedAt 的换库历史")
	}

	// 3. 升级前旧开放段在启动时因模型移出立即关闭，仍须将恢复出的历史硬边界随关段提交
	t2At := kongFPMT0.Add(time.Hour)
	legacyRemoved := KongFPMEpisode{
		ID: "ep-leg-rem", AccountID: 15, Model: "gpt-6.2-sol", StartedAt: kongFPMT0, ShownAt: &t2At, LastValidAt: t2At,
		History: []KongFPMShown{{
			Category: KongFPMCategoryRepeated, Since: t2At,
			Evidence: KongFPMEvidence{TestID: "t2-rem", At: t2At, Category: KongFPMCategorySuspectNew},
		}},
		Shown: &KongFPMShown{Category: KongFPMCategorySuspectNew, Since: t2At.Add(time.Hour)},
	}
	storeRem := &kongFPMFakeStore{
		loaded: KongFPMLoaded{
			Pairs:    []KongFPMPair{{AccountID: 15, Model: "gpt-6.2-sol", EpisodeID: "ep-leg-rem", IncludedAt: kongFPMT0}},
			Episodes: []KongFPMEpisode{legacyRemoved},
		},
	}
	mRem := newKongFingerprintMonitor(KongFingerprintMonitorConfig{Models: []string{"gpt-6.2-astra"}, Interval: 6 * time.Hour, Novelty: 0.10},
		banks, nil, nil, nil, storeRem)
	mRem.now = func() time.Time { return kongFPMT0.Add(3 * time.Hour) }
	require.True(t, mRem.recover())
	require.Equal(t, "stopped", mRem.episodes["ep-leg-rem"].EndReason)
	require.Len(t, storeRem.storedEpisodes["ep-leg-rem"].HardCuts, 1, "启动即移除的旧开放段必须持久化恢复出的历史硬边界")
	require.Equal(t, "t2-rem", storeRem.storedEpisodes["ep-leg-rem"].HardCuts[0].TriggerVID)
}
