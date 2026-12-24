package service

import (
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

// 指纹巡测的归类与测前准入（设计见 DESIGN-openai-fingerprint-monitor.md §1、§3.1）。都是纯函数，状态推进在
// kong_fingerprint_monitor.go。

// 一次测试的归类。
const (
	KongFPMCategoryUnmeasured    = "unmeasured"     // 未测出
	KongFPMCategoryNormal        = "normal"         // 正常
	KongFPMCategoryDowngrade     = "downgrade"      // 降智
	KongFPMCategorySuspectNew    = "suspect_new"    // 疑似新模型
	KongFPMCategorySuspectSwitch = "suspect_switch" // 疑似换成 SwitchedTo
	KongFPMCategorySuspectUnsure = "suspect_unsure" // 疑似换了模型，说不准是哪个
	// KongFPMCategoryRepeated 只用于显示：一段里最近两次异常归类不同。
	KongFPMCategoryRepeated = "repeated_anomalies"
)

// KongFPMTestFacts 是归类一次测试要用的证据：测试刚结束时取自测试器，重启补归类时取自库。
type KongFPMTestFacts struct {
	TestID    string
	StartedAt time.Time
	Target    string
	// Execution 为空表示测试没收尾（进程在测试中途退出）。
	Execution          string
	Verdict            string
	EndReason          string
	FingerprintDecided string
	Parts              []KongFingerprintRunPart
	// Threshold 是开测时的 novelty 阈值。
	Threshold float64
	// Unreleased 是这次测试所用指纹库的未发布类（重启补归类时取自 context.library，升级前的旧记录没有，按空）。
	Unreleased []string
	// UnreleasedFamilies 是这次测试所用指纹库的未发布家族（家族名 -> 成员列表）。
	UnreleasedFamilies map[string][]string
	// RuleVersion 是这次测试的规则版本（"3" 及以上带完整 CompletionSummary）。
	RuleVersion string
	// CompletionSummary 是测试器收尾时按开测库写入的权威摘要（rule_version >= 3 具备）。
	CompletionSummary *KongFPCompletionSummary
	// LibraryDigest 是这次测试所用指纹库的摘要。
	LibraryDigest string
	// Beta1 与 Tau 是这次测试所用指纹库的第一层温度与阈值（重启补归类时取自 context.library，旧记录为 0）。
	Beta1 float64
	Tau   float64
}

// KongFPMEvidence 是一次测试的归类与依据。
type KongFPMEvidence struct {
	TestID     string    `json:"test_id"`
	At         time.Time `json:"at"`
	Category   string    `json:"category"`
	SwitchedTo string    `json:"switched_to,omitempty"`
	// Signals 是命中的全部信号：reported:<名字>、fingerprint:<结论>、luna、novelty。
	Signals            []string `json:"signals,omitempty"`
	ReportedModel      string   `json:"reported_model,omitempty"`
	FingerprintDecided string   `json:"fingerprint_decided,omitempty"`
	Novelty            *float64 `json:"novelty,omitempty"`
	// EpisodeID 是这次测试记进的那一段（没有进行中的段、也没开段时为空）。
	EpisodeID string `json:"episode_id,omitempty"`
	// Note 是归类的附注：重启补归类时现行库与这次测试的库不同，写"按现行库补归类"（回报名是按现行库对照的）。
	Note string `json:"note,omitempty"`
}

// Anomaly 是否算异常。
func (e KongFPMEvidence) Anomaly() bool {
	switch e.Category {
	case KongFPMCategoryDowngrade, KongFPMCategorySuspectNew, KongFPMCategorySuspectSwitch, KongFPMCategorySuspectUnsure:
		return true
	}
	return false
}

// kongFPMClassify 按巡测 §3.1 的 11 条顺序归类，命中即停；命中的全部信号都记进依据。
// 当 f.CompletionSummary 存在（rule_version >= 3）时，优先凭开测库写下的收尾摘要恢复全部 11 条判据，
// 避免原文写失败或换库重启后丢失回报名映射、有效份数、novelty 或未发布合并结果。
func kongFPMClassify(bank *KongFingerprintBank, f KongFPMTestFacts) KongFPMEvidence {
	ev := KongFPMEvidence{TestID: f.TestID, At: f.StartedAt, FingerprintDecided: f.FingerprintDecided}
	if bank != nil && f.LibraryDigest != "" && f.LibraryDigest != bank.Digest() && f.CompletionSummary == nil {
		ev.Note = "按现行库补归类"
	}
	mismatched, reported := "", ""
	valid := make([]float64, 0, len(f.Parts))
	for _, p := range f.Parts {
		if p.ReportedModel != "" && reported == "" {
			reported = p.ReportedModel
		}
		if p.ReportedModel != "" && mismatched == "" && !kongModelSnapshotMatch(f.Target, p.ReportedModel) {
			mismatched = p.ReportedModel
		}
		if p.Valid && p.Novelty != nil {
			valid = append(valid, *p.Novelty)
		}
	}
	var rmSummary *KongFPReportedMismatchSummary
	if f.CompletionSummary != nil && f.CompletionSummary.ReportedMismatch != nil {
		rmSummary = f.CompletionSummary.ReportedMismatch
		if mismatched == "" {
			mismatched = rmSummary.Raw
		}
	}
	// 依据里的回报名：有对不上的取它，否则取第一个回报了的（与目标相符的快照名也留着，与"没回报"区分开）。
	ev.ReportedModel = reported
	if mismatched != "" {
		ev.ReportedModel = mismatched
		ev.Signals = append(ev.Signals, "reported:"+mismatched)
	}
	if f.FingerprintDecided != "" {
		ev.Signals = append(ev.Signals, "fingerprint:"+f.FingerprintDecided)
	}
	lunaDecided := kongGuardLunaModels[f.FingerprintDecided]
	if lunaDecided {
		ev.Signals = append(ev.Signals, "luna")
	}
	unreleasedDecided := f.FingerprintDecided != "" && (slices.Contains(f.Unreleased, f.FingerprintDecided) ||
		kongFPMIsFamilyClass(f.FingerprintDecided, f.UnreleasedFamilies))
	unreleasedParts := ""
	if f.Execution == KongFingerprintExecCompleted && !unreleasedDecided && f.Verdict == KongFingerprintVerdictInconclusive {
		if f.CompletionSummary != nil && f.CompletionSummary.UnreleasedMerge != nil {
			if f.CompletionSummary.UnreleasedMerge.AllValidInUnreleased && f.CompletionSummary.UnreleasedMerge.Confident &&
				len(f.CompletionSummary.UnreleasedMerge.Hits) > 0 {
				hits := append([]string(nil), f.CompletionSummary.UnreleasedMerge.Hits...)
				sort.Strings(hits)
				unreleasedParts = strings.Join(hits, "|")
			}
		} else {
			unreleasedParts = kongFPMUnreleasedParts(bank, f)
		}
		if unreleasedParts != "" {
			ev.Signals = append(ev.Signals, "fingerprint:"+unreleasedParts)
		}
	}
	if f.CompletionSummary != nil && f.CompletionSummary.NoveltyMedian != nil {
		med := *f.CompletionSummary.NoveltyMedian
		ev.Novelty = &med
		if med >= f.Threshold {
			ev.Signals = append(ev.Signals, "novelty")
		}
	} else if len(valid) > 0 {
		median := kongFPMMedian(valid)
		ev.Novelty = &median
		if median >= f.Threshold {
			ev.Signals = append(ev.Signals, "novelty")
		}
	}
	novelHigh := ev.Novelty != nil && *ev.Novelty >= f.Threshold
	hasValid := kongFPMAnyValid(f.Parts)
	if f.CompletionSummary != nil {
		hasValid = f.CompletionSummary.ValidPartCount > 0
	}

	switch {
	case rmSummary != nil:
		switch rmSummary.Kind {
		case "luna":
			ev.Category = KongFPMCategoryDowngrade
		case "published":
			ev.Category, ev.SwitchedTo = KongFPMCategorySuspectSwitch, rmSummary.Model
		default:
			ev.Category = KongFPMCategorySuspectNew
		}
	case mismatched != "":
		known := kongFPMLibraryModel(bank, mismatched)
		switch {
		case kongGuardLunaModels[known]:
			ev.Category = KongFPMCategoryDowngrade
		case known != "":
			ev.Category, ev.SwitchedTo = KongFPMCategorySuspectSwitch, known
		default:
			ev.Category = KongFPMCategorySuspectNew
		}
	case f.EndReason == kongFingerprintEndReportedMismatch:
		// 测试器因回报名对不上收的尾，那一份的记录却没写成（只在旧记录重启补归类时出现）：知道换了，不知道换成什么。
		ev.Category = KongFPMCategorySuspectUnsure
	case f.Execution != KongFingerprintExecCompleted || !hasValid:
		ev.Category = KongFPMCategoryUnmeasured
	case lunaDecided:
		ev.Category = KongFPMCategoryDowngrade
	case unreleasedDecided:
		// 库里的未发布类或未发布家族：归为疑似新模型，依据里的 fingerprint:<暂定名|family:<F>> 就是它。
		ev.Category = KongFPMCategorySuspectNew
	case novelHigh:
		ev.Category = KongFPMCategorySuspectNew
	case f.Verdict == KongFingerprintVerdictMismatch && f.FingerprintDecided != "":
		ev.Category, ev.SwitchedTo = KongFPMCategorySuspectSwitch, kongFPMSwitchTarget(bank, f.Target, f.FingerprintDecided)
	case f.Verdict == KongFingerprintVerdictInconclusive && unreleasedParts != "":
		// 各有效份全部落在独立未发布类或未发布家族内且全部未发布具体模型合并概率达阈值，归为疑似新模型。
		ev.Category = KongFPMCategorySuspectNew
	case f.Verdict == KongFingerprintVerdictInconclusive:
		ev.Category = KongFPMCategorySuspectUnsure
	default:
		ev.Category = KongFPMCategoryNormal
	}
	return ev
}

func kongFPMIsFamilyClass(id string, families map[string][]string) bool {
	if !strings.HasPrefix(id, kongFingerprintFamilyPrefix) {
		return false
	}
	name := strings.TrimPrefix(id, kongFingerprintFamilyPrefix)
	if name == "" {
		return false
	}
	if len(families) == 0 {
		return true
	}
	_, ok := families[name]
	return ok
}

// kongFPMUnreleasedParts 检查判不准的测试是否所有有效份都落在未发布类内，且累计得分下未发布类总概率达到第一层阈值。
// 满足时按 f.Unreleased 顺序返回命中的未发布类（多个以 "|" 连接）；不满足、缺少得分或跨库缺参数时返回空串。
func kongFPMUnreleasedParts(bank *KongFingerprintBank, f KongFPMTestFacts) string {
	if len(f.Unreleased) == 0 {
		return ""
	}
	unreleased := make(map[string]struct{}, len(f.Unreleased))
	for _, m := range f.Unreleased {
		if m != "" {
			unreleased[m] = struct{}{}
		}
	}
	if len(unreleased) == 0 {
		return ""
	}
	sameBank := bank != nil && (f.LibraryDigest == "" || f.LibraryDigest == bank.Digest())
	beta1, tau := f.Beta1, f.Tau
	if beta1 <= 0 || tau <= 0 {
		if !sameBank {
			return ""
		}
		if beta1 <= 0 {
			beta1 = bank.beta1
		}
		if tau <= 0 {
			tau = bank.tau
		}
	}
	if beta1 <= 0 || tau <= 0 || math.IsNaN(beta1) || math.IsInf(beta1, 0) || math.IsNaN(tau) || math.IsInf(tau, 0) {
		return ""
	}
	var cum map[string]float64
	seen := make(map[string]struct{}, len(unreleased))
	validCount := 0
	for _, p := range f.Parts {
		if !p.Valid {
			continue
		}
		validCount++
		if _, ok := unreleased[p.Attribution]; !ok || len(p.Scores) == 0 {
			return ""
		}
		if _, ok := p.Scores[p.Attribution]; !ok {
			return ""
		}
		if cum == nil {
			cum = make(map[string]float64, len(p.Scores))
			for m, v := range p.Scores {
				if math.IsNaN(v) || math.IsInf(v, 0) {
					return ""
				}
				cum[m] = v
			}
		} else {
			if len(p.Scores) != len(cum) {
				return ""
			}
			for m, v := range p.Scores {
				if _, exists := cum[m]; !exists || math.IsNaN(v) || math.IsInf(v, 0) {
					return ""
				}
				cum[m] += v
			}
		}
		seen[p.Attribution] = struct{}{}
	}
	if validCount == 0 || len(cum) == 0 {
		return ""
	}
	// 得分表必须包含目标模型（已知模型），避免只有未发布类的残缺得分表恒得概率 1。
	if f.Target == "" {
		return ""
	}
	if _, ok := cum[f.Target]; !ok {
		return ""
	}
	if _, targetUnreleased := unreleased[f.Target]; targetUnreleased {
		return ""
	}
	if sameBank {
		for _, m := range bank.Models {
			if _, ok := cum[m]; !ok {
				return ""
			}
		}
	}
	keys := make([]string, 0, len(cum))
	top := math.Inf(-1)
	for m, v := range cum {
		keys = append(keys, m)
		if v > top {
			top = v
		}
	}
	sort.Strings(keys)
	var total, unreleasedWeight float64
	for _, m := range keys {
		w := math.Exp(beta1 * (cum[m] - top))
		total += w
		if _, ok := unreleased[m]; ok {
			unreleasedWeight += w
		}
	}
	if total <= 0 || math.IsNaN(total) || !(unreleasedWeight/total >= tau) {
		return ""
	}
	hit := make([]string, 0, len(seen))
	added := make(map[string]struct{}, len(seen))
	for _, m := range f.Unreleased {
		if _, ok := seen[m]; ok {
			if _, dup := added[m]; !dup {
				added[m] = struct{}{}
				hit = append(hit, m)
			}
		}
	}
	return strings.Join(hit, "|")
}

func kongFPMAnyValid(parts []KongFingerprintRunPart) bool {
	for _, p := range parts {
		if p.Valid {
			return true
		}
	}
	return false
}

// kongFPMLibraryModel 按测试器的快照规则把回报名对到库里的模型；对不上返回空串。未发布类跳过：暂定名是我们起的，上游不会
// 回报它。
func kongFPMLibraryModel(bank *KongFingerprintBank, reported string) string {
	for _, m := range bank.Models {
		if !bank.IsUnreleased(m) && kongModelSnapshotMatch(m, reported) {
			return m
		}
	}
	return ""
}

// kongFPMSwitchTarget 是"疑似换成"指向的模型。目标不在难分的一对里、结论却落在这一对上时，测试器只给出两者中
// 概率较高的一个（不过第二层），这时写成这一对。
func kongFPMSwitchTarget(bank *KongFingerprintBank, target, decided string) string {
	if strings.Contains(decided, "|") {
		return decided
	}
	g := bank.Group
	inGroup := func(m string) bool { return m == g[0] || m == g[1] }
	if inGroup(decided) && !inGroup(target) {
		return g[0] + "|" + g[1]
	}
	return decided
}

func kongFPMMedian(values []float64) float64 {
	s := append([]float64(nil), values...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// 跳过的原因（§1）。
const (
	KongFPMSkipRateLimited      = "rate_limited"
	KongFPMSkipQuotaReadFailed  = "quota_read_failed"
	KongFPMSkipFreePlan         = "free_plan"
	KongFPMSkipQuotaUnknown     = "quota_unknown"
	KongFPMSkipQuotaExhausted   = "quota_exhausted"
	KongFPMSkipWindowNotStarted = "window_not_started"
	KongFPMSkipNearReset        = "near_reset"
	KongFPMSkipBusy             = "busy"
	KongFPMSkipAccountInvalid   = "account_invalid"
	// KongFPMSkipNotInBank：目标不在现行指纹库里，或在库里是未发布类。
	KongFPMSkipNotInBank = "not_in_bank"
	// KongFPMSkipStateWriteFailed：开测前的巡测状态写不进库，不开测。
	KongFPMSkipStateWriteFailed = "state_write_failed"
)

const (
	// kongFPMQuotaStop 是窗口读数的上限：到了它就再测要扣 credits，或者只会拿到 429。
	kongFPMQuotaStop = 99.0
	// kongFPMNearReset：可调度账号离周重置不到这么久时不开测，补发的份可能成为新窗口的第一个请求。
	kongFPMNearReset = 15 * time.Minute
)

// KongFPMSnapshot 是一次巡测额度读取的准入快照：只来自那次读取的响应，经与写回相同的窗口转换。
type KongFPMSnapshot struct {
	PlanType string         `json:"plan_type"`
	Codex    map[string]any `json:"codex"`
	ReadAt   time.Time      `json:"read_at"`
	// Identity 是读取时账号对应的上游账号（kongFPMIdentity），账号被重新授权成别的上游账号后这份快照就不再用。
	Identity string `json:"identity,omitempty"`
}

// kongFPMIdentity 是账号对应的上游 ChatGPT 账号标识（带前缀区分来源；两者皆空返回空串）。
func kongFPMIdentity(a *Account) string {
	if a == nil {
		return ""
	}
	if id := strings.TrimSpace(a.GetCredential("chatgpt_account_id")); id != "" {
		return "acct:" + id
	}
	if id := strings.TrimSpace(a.GetCredential("organization_id")); id != "" {
		return "org:" + id
	}
	return ""
}

// kongFPMIdentityHasPrefix 判断身份串是否已按带前缀规范编码（兼容升级前无前缀旧值）。
func kongFPMIdentityHasPrefix(id string) bool {
	return strings.HasPrefix(id, "acct:") || strings.HasPrefix(id, "org:")
}

// kongFPMSnapshotFrom 从额度接口的响应生成准入快照；recorded 是账号此刻的 extra，只用来判定单主窗口属于哪个窗口。
func kongFPMSnapshotFrom(recorded map[string]any, usage *OpenAIQuotaUsage, readAt time.Time) KongFPMSnapshot {
	snap := KongFPMSnapshot{ReadAt: readAt.UTC()}
	if usage == nil {
		return snap
	}
	snap.PlanType = strings.ToLower(strings.TrimSpace(usage.PlanType))
	snap.Codex = kongQuotaUsageUpdates(recorded, usage)
	return snap
}

// kongFPMAdmit 按准入快照判断现在能不能测；能测返回空串，否则返回跳过的原因。
func kongFPMAdmit(account *Account, snap KongFPMSnapshot, now time.Time) string {
	if snap.PlanType == "free" || strings.EqualFold(strings.TrimSpace(account.GetCredential("plan_type")), "free") {
		return KongFPMSkipFreePlan
	}
	if snap.Codex == nil {
		return KongFPMSkipQuotaUnknown
	}
	week := kongPlanWindowState(snap.Codex, "7d", now)
	switch week.State {
	case "active":
		if week.Used == nil {
			return KongFPMSkipQuotaUnknown
		}
		if *week.Used >= kongFPMQuotaStop {
			return KongFPMSkipQuotaExhausted
		}
		if account.Schedulable && week.ResetAt != nil && week.ResetAt.Sub(now) < kongFPMNearReset {
			return KongFPMSkipNearReset
		}
	case "inactive":
		if account.Schedulable {
			return KongFPMSkipWindowNotStarted
		}
	default:
		return KongFPMSkipQuotaUnknown
	}
	short := kongPlanWindowState(snap.Codex, "5h", now)
	switch short.State {
	case "not_applicable":
	case "inactive":
		if account.Schedulable {
			return KongFPMSkipWindowNotStarted
		}
	case "active":
		if short.Used == nil {
			return KongFPMSkipQuotaUnknown
		}
		if *short.Used >= kongFPMQuotaStop {
			return KongFPMSkipQuotaExhausted
		}
	default:
		return KongFPMSkipQuotaUnknown
	}
	return ""
}

// kongFPMInScope 判断账号是否在巡测范围内（§1）：OpenAI OAuth、状态 active，影子账号与 Agent Identity 账号除外；正因被上游
// 限制而静置的账号也除外，静置期间不发模型请求。
func kongFPMInScope(a *Account) bool {
	return a != nil && a.IsOpenAIOAuth() && a.Status == StatusActive && !a.IsShadow() && !a.IsOpenAIAgentIdentity() && !kongGuardRestricted(a)
}

// kongFPMRateLimited 是账号此刻是否在被上游限流。
func kongFPMRateLimited(a *Account, now time.Time) bool {
	return a.RateLimitResetAt != nil && a.RateLimitResetAt.After(now)
}
