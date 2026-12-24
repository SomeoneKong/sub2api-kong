package service

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

const kongFPMSubversionRuleVersion = 1

func kongFPMCurrentBaseline(bank *KongFingerprintBank) KongFPMBaseline {
	if bank == nil {
		return KongFPMBaseline{RuleVersion: kongFPMSubversionRuleVersion}
	}
	return KongFPMBaseline{BankDigest: bank.Digest(), RuleVersion: kongFPMSubversionRuleVersion}
}

func kongFPMBaselineEqual(a *KongFPMBaseline, b KongFPMBaseline) bool {
	return a != nil && a.BankDigest == b.BankDigest && a.RuleVersion == b.RuleVersion
}

func kongFPMIsRuleV3Plus(rv string) bool {
	n, err := strconv.Atoi(strings.TrimSpace(rv))
	return err == nil && n >= 3
}

func kongFPMEpisodeCutAt(ep *KongFPMEpisode) time.Time {
	cut := kongNormTime(ep.StartedAt)
	for _, hc := range ep.HardCuts {
		t := kongNormTime(hc.At)
		if t.After(cut) {
			cut = t
		}
	}
	return cut
}

// kongFPMIsHardCutExcluded 判断测试 t 是否被段硬边界排除：
// 1. started_at 严格早于最新硬边界时刻；
// 2. 或 t 本身是某条 category_changed 硬边界的触发测试（保留 identity_changed 后同刻开测的合法测试）。
func kongFPMIsHardCutExcluded(ep *KongFPMEpisode, t KongFPMReplayTest) bool {
	st := kongNormTime(t.StartedAt)
	cutAt := kongFPMEpisodeCutAt(ep)
	if st.Before(cutAt) {
		return true
	}
	for _, hc := range ep.HardCuts {
		if hc.Kind != "category_changed" {
			continue
		}
		if hc.TriggerVID != "" {
			if t.VerificationID == hc.TriggerVID {
				return true
			}
		} else if st.Equal(kongNormTime(hc.At)) {
			return true
		}
	}
	return false
}

// kongFPMEligiblePart 是通过单份候选资格检查的探测及在指定库下的得分。
type kongFPMEligiblePart struct {
	VerificationID string
	PartIndex      int
	CreatedAt      time.Time
	Scores         map[string]float64
}

// kongFPMPartEligibleForFamily 实现第一步（纯函数，无区间依赖）：
// 有效原文且至少 7 题非空词特征且总词数 >= 50；无回报名冲突；指定库 B 下第一层最高归属为 family:<F> 且 P_L1 >= 0.95。
func kongFPMPartEligibleForFamily(bank *KongFingerprintBank, target string, p KongFPMReplayPart) (family string, scores map[string]float64, ok bool) {
	if bank == nil || !p.Valid || strings.TrimSpace(p.AnswerText) == "" {
		return "", nil, false
	}
	if p.ReportedModel != "" && !kongModelSnapshotMatch(target, p.ReportedModel) {
		return "", nil, false
	}
	nonEmptySect, totalWords := bank.PartFeatureStats(p.AnswerText)
	if nonEmptySect < kongFPMSubversionMinSect || totalWords < kongFPMSubversionMinWords {
		return "", nil, false
	}
	if p.LibraryDigest == bank.Digest() && len(p.Scores) == len(bank.Models) {
		allFinite := true
		for _, m := range bank.Models {
			v, has := p.Scores[m]
			if !has || !kongTextFinite(v) {
				allFinite = false
				break
			}
		}
		if allFinite {
			scores = p.Scores
		}
	}
	if scores == nil {
		scored := bank.ScoreAnswer(p.AnswerText)
		if scored.SectionCount < kongFingerprintMinSections {
			return "", nil, false
		}
		scores = scored.Scores
	}
	probs := bank.Level1Probs(scores)
	if len(probs) == 0 {
		return "", nil, false
	}
	top := kongTextTop(probs)
	fname, isFam := bank.ParseFamilyClass(top.Class)
	if !isFam || !(top.Probability >= kongFPMSubversionMinL1Prob) {
		return "", nil, false
	}
	return fname, scores, true
}

const (
	kongFPMSpanClassA = "A"
	kongFPMSpanClassB = "B"
	kongFPMSpanClassC = "C"
)

// kongFPMClassifyTestForSpan 实现四步互斥判定树中的 ②(B)、③(A)、④(C) 分支（① D 类硬边界由外层先判定）。
func kongFPMClassifyTestForSpan(bank *KongFingerprintBank, t KongFPMReplayTest) (cls string, family string, eligible []kongFPMEligiblePart) {
	// ② B 类：原巡测正式中性归类优先，绝不贡献样本
	if t.Category == KongFPMCategoryNormal || t.Category == KongFPMCategoryUnmeasured {
		return kongFPMSpanClassB, "", nil
	}
	// ③ A 类：仅原 suspect_new 允许按指定库重解释为单一未发布家族
	if bank == nil || t.Category != KongFPMCategorySuspectNew {
		return kongFPMSpanClassC, "", nil
	}
	if t.CompletionSummary != nil && t.CompletionSummary.ReportedMismatch != nil {
		return kongFPMSpanClassC, "", nil
	}
	if t.ReportedModel != "" && !kongModelSnapshotMatch(t.TargetModel, t.ReportedModel) {
		return kongFPMSpanClassC, "", nil
	}
	if t.EndReason == "reported_model_mismatch" {
		return kongFPMSpanClassC, "", nil
	}
	validParts := make([]KongFPMReplayPart, 0, len(t.Parts))
	for _, p := range t.Parts {
		if p.ReportedModel != "" && !kongModelSnapshotMatch(t.TargetModel, p.ReportedModel) {
			return kongFPMSpanClassC, "", nil
		}
		if p.Valid {
			validParts = append(validParts, p)
		}
	}
	if kongFPMIsRuleV3Plus(t.RuleVersion) {
		if t.CompletionSummary == nil || t.CompletionSummary.ValidPartCount <= 0 || len(validParts) != t.CompletionSummary.ValidPartCount {
			return kongFPMSpanClassC, "", nil
		}
	} else if len(validParts) == 0 {
		return kongFPMSpanClassC, "", nil
	}
	// novelty 用指定库 B 重算，与该次测试开测时记录的阈值比较
	novelties := make([]float64, 0, len(validParts))
	for _, p := range validParts {
		if strings.TrimSpace(p.AnswerText) == "" {
			return kongFPMSpanClassC, "", nil
		}
		nov, ok := bank.Novelty(p.AnswerText)
		if !ok || !kongTextFinite(nov) {
			return kongFPMSpanClassC, "", nil
		}
		novelties = append(novelties, nov)
	}
	if !(kongFPMMedian(novelties) < t.Threshold) {
		return kongFPMSpanClassC, "", nil
	}
	// 全部有效份必须均通过第一步并归属同一个家族 F
	eligible = make([]kongFPMEligiblePart, 0, len(validParts))
	for _, p := range validParts {
		fname, scores, ok := kongFPMPartEligibleForFamily(bank, t.TargetModel, p)
		if !ok {
			return kongFPMSpanClassC, "", nil
		}
		if family == "" {
			family = fname
		} else if family != fname {
			return kongFPMSpanClassC, "", nil
		}
		createdAt := p.CreatedAt
		if createdAt.IsZero() {
			createdAt = t.StartedAt
		}
		eligible = append(eligible, kongFPMEligiblePart{
			VerificationID: t.VerificationID,
			PartIndex:      p.PartIndex,
			CreatedAt:      createdAt,
			Scores:         scores,
		})
	}
	if family == "" || len(eligible) == 0 {
		return kongFPMSpanClassC, "", nil
	}
	return kongFPMSpanClassA, family, eligible
}

// kongFPMComputeWindowSnapshot 实现第三步：去重、按最新合格探测时刻锚定 24h 时效、取最近 W=10 份并做纯无状态三态映射。
func kongFPMComputeWindowSnapshot(bank *KongFingerprintBank, family string, lastConfirmed *KongFPMLastConfirmed, parts []kongFPMEligiblePart) *KongFPMSubversionSnapshot {
	if bank == nil || family == "" {
		return nil
	}
	if _, ok := bank.UnreleasedFamily(family); !ok {
		return nil
	}
	// 按 (verification_id, part_index) 严格去重
	type partKey struct {
		vid string
		idx int
	}
	dedup := make(map[partKey]kongFPMEligiblePart, len(parts))
	for _, p := range parts {
		dedup[partKey{p.VerificationID, p.PartIndex}] = p
	}
	unique := make([]kongFPMEligiblePart, 0, len(dedup))
	var latest time.Time
	for _, p := range dedup {
		unique = append(unique, p)
		if latest.IsZero() || p.CreatedAt.After(latest) {
			latest = p.CreatedAt
		}
	}
	if len(unique) == 0 {
		return &KongFPMSubversionSnapshot{
			Family:        family,
			State:         "collecting",
			Parts:         0,
			MinParts:      kongFPMSubversionMinParts,
			WindowSize:    kongFPMSubversionWindowSize,
			LastConfirmed: kongFPMCopyLastConfirmed(lastConfirmed),
			BankDigest:    bank.Digest(),
		}
	}
	cutoff := latest.Add(-time.Duration(kongFPMSubversionMaxAge) * time.Second)
	recent := make([]kongFPMEligiblePart, 0, len(unique))
	for _, p := range unique {
		if !p.CreatedAt.Before(cutoff) {
			recent = append(recent, p)
		}
	}
	sort.Slice(recent, func(i, j int) bool {
		if !recent[i].CreatedAt.Equal(recent[j].CreatedAt) {
			return recent[i].CreatedAt.Before(recent[j].CreatedAt)
		}
		if recent[i].VerificationID != recent[j].VerificationID {
			return recent[i].VerificationID < recent[j].VerificationID
		}
		return recent[i].PartIndex < recent[j].PartIndex
	})
	if len(recent) > kongFPMSubversionWindowSize {
		recent = recent[len(recent)-kongFPMSubversionWindowSize:]
	}
	scores := make([]map[string]float64, len(recent))
	for i, p := range recent {
		scores[i] = p.Scores
	}
	state, member, support, ok := bank.FamilyWindowState(family, scores)
	if !ok {
		return nil
	}
	var memberPtr *string
	if state == "confirmed" && member != "" {
		m := member
		memberPtr = &m
	}
	latestCopy := kongNormTime(latest)
	return &KongFPMSubversionSnapshot{
		Family:         family,
		State:          state,
		Member:         memberPtr,
		Parts:          len(recent),
		MinParts:       kongFPMSubversionMinParts,
		WindowSize:     kongFPMSubversionWindowSize,
		WindowLatestAt: &latestCopy,
		LastConfirmed:  kongFPMCopyLastConfirmed(lastConfirmed),
		Support:        support,
		BankDigest:     bank.Digest(),
	}
}

func kongFPMCopyLastConfirmed(lc *KongFPMLastConfirmed) *KongFPMLastConfirmed {
	if lc == nil {
		return nil
	}
	cp := *lc
	return &cp
}

func kongFPMAppendSubversionHistory(ep *KongFPMEpisode, entry KongFPMSubversionHistoryEntry) bool {
	if entry.Key != "" {
		for _, existing := range ep.SubversionHistory {
			if existing.Key == entry.Key {
				return false
			}
		}
	}
	ep.SubversionHistory = append(ep.SubversionHistory, entry)
	return true
}

func kongFPMSortReplayTests(tests []KongFPMReplayTest) []KongFPMReplayTest {
	out := append([]KongFPMReplayTest(nil), tests...)
	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.Before(out[j].StartedAt)
		}
		return out[i].VerificationID < out[j].VerificationID
	})
	return out
}

// kongFPMReconstructSpanFromTests 在指定库 bank 下按四步判定树重放硬边界之后的有序历史测试，
// 返回最新的活动 family_span（不含 last_confirmed）、入窗合格单份以及截止测试 ID。
func kongFPMReconstructSpanFromTests(ep *KongFPMEpisode, bank *KongFingerprintBank, tests []KongFPMReplayTest) (span *KongFPMFamilySpan, accepted []kongFPMEligiblePart, cutoffVID string) {
	ordered := kongFPMSortReplayTests(tests)
	for _, t := range ordered {
		if kongFPMIsHardCutExcluded(ep, t) {
			continue
		}
		cutoffVID = t.VerificationID
		cls, fname, parts := kongFPMClassifyTestForSpan(bank, t)
		switch cls {
		case kongFPMSpanClassB:
			// 中性测试保留当前区间，不贡献样本
		case kongFPMSpanClassA:
			if span == nil || span.Family != fname {
				span = &KongFPMFamilySpan{
					Family:              fname,
					StartedAt:           kongNormTime(t.StartedAt),
					StartVerificationID: t.VerificationID,
				}
				accepted = append([]kongFPMEligiblePart(nil), parts...)
			} else {
				accepted = append(accepted, parts...)
			}
		default: // C 类
			span = nil
			accepted = nil
		}
	}
	return span, accepted, cutoffVID
}

// kongFPMAlignEpisodeBaseline 将开放段已持久化的历史证据对齐到现行有效基线（换库、回滚、启动选库或规则升级）。
// 严格遵循 §3.4 书签对齐规则与 bank_reinterpreted / cleared_bank 历史语义。
func kongFPMAlignEpisodeBaseline(ep *KongFPMEpisode, bank *KongFingerprintBank, baselineSeq int64, persistedTests []KongFPMReplayTest, at time.Time) {
	if ep == nil || ep.EndedAt != nil {
		return
	}
	at = kongNormTime(at)
	baseline := kongFPMCurrentBaseline(bank)
	oldSpan := ep.FamilySpan
	oldConfirmedMember := ""
	if ep.Subversion != nil && ep.Subversion.State == "confirmed" {
		oldConfirmedMember = ep.Subversion.MemberValue()
	}
	var oldBookmark *KongFPMLastConfirmed
	if oldSpan != nil {
		oldBookmark = oldSpan.LastConfirmed
	}

	newSpan, accepted, cutoffVID := kongFPMReconstructSpanFromTests(ep, bank, persistedTests)
	var newSnap *KongFPMSubversionSnapshot
	if newSpan != nil {
		newSnap = kongFPMComputeWindowSnapshot(bank, newSpan.Family, nil, accepted)
		if newSnap == nil {
			newSpan = nil
		}
	}

	newConfirmedMember := ""
	if newSnap != nil && newSnap.State == "confirmed" {
		newConfirmedMember = newSnap.MemberValue()
		// 书签迁移规则（基线变化）：只要旧书签成员与新确认成员相同（即使家族更名），保留原 at、仅更新基线
		if oldBookmark != nil && oldBookmark.Member == newConfirmedMember {
			newSpan.LastConfirmed = &KongFPMLastConfirmed{
				Member:      newConfirmedMember,
				At:          kongNormTime(oldBookmark.At),
				BankDigest:  baseline.BankDigest,
				RuleVersion: baseline.RuleVersion,
			}
		} else {
			newSpan.LastConfirmed = &KongFPMLastConfirmed{
				Member:      newConfirmedMember,
				At:          at,
				BankDigest:  baseline.BankDigest,
				RuleVersion: baseline.RuleVersion,
			}
		}
		newSnap.LastConfirmed = kongFPMCopyLastConfirmed(newSpan.LastConfirmed)
	} else if newSpan != nil {
		// 新基线未确认：无条件清空旧书签
		newSpan.LastConfirmed = nil
		if newSnap != nil {
			newSnap.LastConfirmed = nil
		}
	}

	if oldConfirmedMember != newConfirmedMember {
		famName := ""
		if newSpan != nil {
			famName = newSpan.Family
		} else if oldSpan != nil {
			famName = oldSpan.Family
		}
		key := fmt.Sprintf("%s|%d|%s:%d|reinterp|%s|%s",
			ep.ID, baselineSeq, baseline.BankDigest, baseline.RuleVersion, oldConfirmedMember, newConfirmedMember)
		kongFPMAppendSubversionHistory(ep, KongFPMSubversionHistoryEntry{
			Key:         key,
			At:          at,
			Kind:        "bank_reinterpreted",
			Family:      famName,
			From:        oldConfirmedMember,
			To:          newConfirmedMember,
			BankDigest:  baseline.BankDigest,
			BaselineSeq: baselineSeq,
		})
	} else if oldSpan != nil && newSpan == nil && oldConfirmedMember == "" {
		key := fmt.Sprintf("%s|%d|cleared_bank", ep.ID, baselineSeq)
		kongFPMAppendSubversionHistory(ep, KongFPMSubversionHistoryEntry{
			Key:         key,
			At:          at,
			Kind:        "cleared",
			Family:      oldSpan.Family,
			Reason:      "bank_changed",
			BankDigest:  baseline.BankDigest,
			BaselineSeq: baselineSeq,
		})
	}

	ep.FamilySpan = newSpan
	ep.Subversion = newSnap
	ep.EvalBaseline = &baseline
	if cutoffVID != "" {
		ep.EvalCutoffVID = cutoffVID
	}
	ep.SubversionPending = false
	ep.SubversionRefreshPending = false
}

// kongFPMApplyTestOnAlignedBaseline 在段已对齐到现行基线 bank 的前提下，将新测试 t 作为新增观测纳入段状态。
// priorTests 是本段中位于 t 之前的全部已知测试（不含 t）。
func kongFPMApplyTestOnAlignedBaseline(ep *KongFPMEpisode, bank *KongFingerprintBank, priorTests []KongFPMReplayTest, t KongFPMReplayTest, at time.Time) {
	if ep == nil || ep.EndedAt != nil {
		return
	}
	at = kongNormTime(at)
	baseline := kongFPMCurrentBaseline(bank)
	if kongFPMIsHardCutExcluded(ep, t) {
		ep.EvalBaseline = &baseline
		return
	}
	cls, fname, tParts := kongFPMClassifyTestForSpan(bank, t)
	ep.EvalBaseline = &baseline
	ep.EvalCutoffVID = t.VerificationID

	switch cls {
	case kongFPMSpanClassB:
		// B 类中性测试：保留现有区间与书签，绝不刷新 last_confirmed.at
		return
	case kongFPMSpanClassC:
		if ep.FamilySpan != nil {
			old := ep.FamilySpan
			key := fmt.Sprintf("%s|%s|cleared|%s|category_or_non_family", ep.ID, old.StartVerificationID, t.VerificationID)
			kongFPMAppendSubversionHistory(ep, KongFPMSubversionHistoryEntry{
				Key:        key,
				At:         at,
				Kind:       "cleared",
				Family:     old.Family,
				Reason:     "non_family_anomaly",
				TriggerVID: t.VerificationID,
				BankDigest: baseline.BankDigest,
			})
		}
		ep.FamilySpan = nil
		ep.Subversion = nil
		return
	case kongFPMSpanClassA:
		// 若原区间属于另一家族 G != F，先结束旧区间并记 cleared(family_changed)
		if ep.FamilySpan != nil && ep.FamilySpan.Family != fname {
			old := ep.FamilySpan
			key := fmt.Sprintf("%s|%s|cleared|%s|family_changed", ep.ID, old.StartVerificationID, t.VerificationID)
			kongFPMAppendSubversionHistory(ep, KongFPMSubversionHistoryEntry{
				Key:        key,
				At:         at,
				Kind:       "cleared",
				Family:     old.Family,
				Reason:     "family_changed",
				TriggerVID: t.VerificationID,
				BankDigest: baseline.BankDigest,
			})
			ep.FamilySpan = nil
			ep.Subversion = nil
		}
		if ep.FamilySpan == nil {
			ep.FamilySpan = &KongFPMFamilySpan{
				Family:              fname,
				StartedAt:           kongNormTime(t.StartedAt),
				StartVerificationID: t.VerificationID,
			}
		}
		spanStart := kongNormTime(ep.FamilySpan.StartedAt)
		// 收集本区间内 [span.StartedAt, t] 的全部 A 类合格单份；显式保留 StartVerificationID，避免旧段高精度时间误差漏掉首测
		accepted := make([]kongFPMEligiblePart, 0, len(tParts)+10)
		for _, pt := range kongFPMSortReplayTests(priorTests) {
			if pt.VerificationID == t.VerificationID || kongFPMIsHardCutExcluded(ep, pt) {
				continue
			}
			if pt.VerificationID != ep.FamilySpan.StartVerificationID && kongNormTime(pt.StartedAt).Before(spanStart) {
				continue
			}
			pcls, pfname, pparts := kongFPMClassifyTestForSpan(bank, pt)
			if pcls == kongFPMSpanClassA && pfname == fname {
				accepted = append(accepted, pparts...)
			}
		}
		accepted = append(accepted, tParts...)

		prevBookmark := kongFPMCopyLastConfirmed(ep.FamilySpan.LastConfirmed)
		snap := kongFPMComputeWindowSnapshot(bank, fname, prevBookmark, accepted)
		if snap == nil {
			ep.FamilySpan = nil
			ep.Subversion = nil
			return
		}
		if snap.State == "confirmed" {
			mName := snap.MemberValue()
			newLC := &KongFPMLastConfirmed{
				Member:      mName,
				At:          at,
				BankDigest:  baseline.BankDigest,
				RuleVersion: baseline.RuleVersion,
			}
			ep.FamilySpan.LastConfirmed = newLC
			snap.LastConfirmed = kongFPMCopyLastConfirmed(newLC)
			if prevBookmark == nil {
				key := fmt.Sprintf("%s|%s|%s:%d|confirmed|%s|%s",
					ep.ID, ep.FamilySpan.StartVerificationID, baseline.BankDigest, baseline.RuleVersion, t.VerificationID, mName)
				kongFPMAppendSubversionHistory(ep, KongFPMSubversionHistoryEntry{
					Key:        key,
					At:         at,
					Kind:       "confirmed",
					Family:     fname,
					To:         mName,
					TriggerVID: t.VerificationID,
					BankDigest: baseline.BankDigest,
				})
			} else if prevBookmark.Member != mName {
				key := fmt.Sprintf("%s|%s|%s:%d|switch|%s|%s|%s",
					ep.ID, ep.FamilySpan.StartVerificationID, baseline.BankDigest, baseline.RuleVersion, t.VerificationID, prevBookmark.Member, mName)
				kongFPMAppendSubversionHistory(ep, KongFPMSubversionHistoryEntry{
					Key:        key,
					At:         at,
					Kind:       "observed_switch",
					Family:     fname,
					From:       prevBookmark.Member,
					To:         mName,
					TriggerVID: t.VerificationID,
					BankDigest: baseline.BankDigest,
				})
			}
		}
		ep.Subversion = snap
	}
}

// kongFPMSeedLegacyHardCuts 从升级前的旧开放段（无 EvalBaseline 且无 HardCuts）已保存的显示历史中，
// 恢复有明确依据的非 suspect_new 大类硬边界，避免升级首次重放将确立旧大类的触发测试误计入家族窗口。
func kongFPMSeedLegacyHardCuts(ep *KongFPMEpisode) bool {
	if ep == nil || ep.EvalBaseline != nil || len(ep.HardCuts) > 0 {
		return false
	}
	shownSeq := make([]KongFPMShown, 0, len(ep.History)+1)
	shownSeq = append(shownSeq, ep.History...)
	if ep.Shown != nil {
		shownSeq = append(shownSeq, *ep.Shown)
	}
	seen := make(map[int64]bool, len(shownSeq))
	added := false
	for _, sh := range shownSeq {
		if sh.Category == "" || sh.Category == KongFPMCategorySuspectNew || sh.Since.IsZero() {
			continue
		}
		cutAt := kongNormTime(sh.Since)
		ns := cutAt.UnixNano()
		if seen[ns] {
			continue
		}
		seen[ns] = true
		hc := KongFPMHardCut{At: cutAt, Kind: "category_changed"}
		if sh.Evidence.TestID != "" && !sh.Evidence.At.IsZero() && kongNormTime(sh.Evidence.At).Equal(cutAt) {
			hc.TriggerVID = sh.Evidence.TestID
		}
		ep.HardCuts = append(ep.HardCuts, hc)
		added = true
	}
	return added
}

// kongFPMCutEpisodeSpan 截断开放段的活动家族区间并记录持久硬边界（D 类：identity_changed / category_changed）。
func kongFPMCutEpisodeSpan(ep *KongFPMEpisode, cutAt time.Time, kind, triggerOrCut, bankDigest string) {
	if ep == nil || ep.EndedAt != nil {
		return
	}
	cutAt = kongNormTime(cutAt)
	hc := KongFPMHardCut{At: cutAt, Kind: kind}
	if kind == "category_changed" {
		hc.TriggerVID = triggerOrCut
	}
	dup := false
	for _, existing := range ep.HardCuts {
		if existing.Kind != hc.Kind {
			continue
		}
		if hc.Kind == "category_changed" {
			if hc.TriggerVID != "" && existing.TriggerVID == hc.TriggerVID {
				dup = true
				break
			}
			if hc.TriggerVID == "" && existing.TriggerVID == "" && kongNormTime(existing.At).Equal(cutAt) {
				dup = true
				break
			}
		}
	}
	if !dup {
		ep.HardCuts = append(ep.HardCuts, hc)
	}
	if ep.FamilySpan != nil {
		old := ep.FamilySpan
		key := fmt.Sprintf("%s|%s|cleared|%s|%s", ep.ID, old.StartVerificationID, triggerOrCut, kind)
		kongFPMAppendSubversionHistory(ep, KongFPMSubversionHistoryEntry{
			Key:        key,
			At:         cutAt,
			Kind:       "cleared",
			Family:     old.Family,
			Reason:     kind,
			TriggerVID: hc.TriggerVID,
			BankDigest: bankDigest,
		})
	}
	ep.FamilySpan = nil
	ep.Subversion = nil
}

// kongFPMReplayTestFromFacts 将单次测试的运行时/补归类事实转换成跨轮重放输入。
func kongFPMReplayTestFromFacts(f KongFPMTestFacts, ev KongFPMEvidence, finishedAt time.Time, accountID int64) KongFPMReplayTest {
	parts := make([]KongFPMReplayPart, 0, len(f.Parts))
	for i, p := range f.Parts {
		idx := p.PartIndex
		if idx <= 0 {
			idx = i + 1
		}
		parts = append(parts, KongFPMReplayPart{
			VerificationID: f.TestID,
			PartIndex:      idx,
			CreatedAt:      p.CreatedAt,
			AnswerText:     p.AnswerText,
			ReportedModel:  p.ReportedModel,
			Valid:          p.Valid,
			Scores:         p.Scores,
			LibraryDigest:  f.LibraryDigest,
		})
	}
	return KongFPMReplayTest{
		VerificationID:    f.TestID,
		AccountID:         accountID,
		TargetModel:       f.Target,
		StartedAt:         f.StartedAt,
		FinishedAt:        finishedAt,
		RuleVersion:       f.RuleVersion,
		Threshold:         f.Threshold,
		Category:          ev.Category,
		ReportedModel:     ev.ReportedModel,
		EndReason:         f.EndReason,
		CompletionSummary: f.CompletionSummary,
		Parts:             parts,
	}
}
