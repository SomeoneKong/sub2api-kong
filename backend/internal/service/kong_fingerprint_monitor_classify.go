package service

import (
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
	// LibraryDigest 是这次测试所用指纹库的摘要。
	LibraryDigest string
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

// kongFPMClassify 按 §3.1 的顺序归类，命中即停；命中的全部信号都记进依据。bank 用来把回报名对到库里的模型、取难分的一对：
// 当场归类时是这次测试的库，重启补归类时是现行库；指纹结论是否指向未发布类按 f.Unreleased 判断。
func kongFPMClassify(bank *KongFingerprintBank, f KongFPMTestFacts) KongFPMEvidence {
	ev := KongFPMEvidence{TestID: f.TestID, At: f.StartedAt, FingerprintDecided: f.FingerprintDecided}
	if f.LibraryDigest != bank.Digest() {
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
	unreleasedDecided := f.FingerprintDecided != "" && slices.Contains(f.Unreleased, f.FingerprintDecided)
	if len(valid) > 0 {
		median := kongFPMMedian(valid)
		ev.Novelty = &median
		if median >= f.Threshold {
			ev.Signals = append(ev.Signals, "novelty")
		}
	}
	novelHigh := ev.Novelty != nil && *ev.Novelty >= f.Threshold

	switch {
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
		// 测试器因回报名对不上收的尾，那一份的记录却没写成（只在重启补归类时出现）：知道换了，不知道换成什么。
		ev.Category = KongFPMCategorySuspectUnsure
	case f.Execution != KongFingerprintExecCompleted || !kongFPMAnyValid(f.Parts):
		ev.Category = KongFPMCategoryUnmeasured
	case lunaDecided:
		ev.Category = KongFPMCategoryDowngrade
	case unreleasedDecided:
		// 库里的未发布类（暂定名）：已经认出是哪一个新模型，依据里的 fingerprint:<暂定名> 就是它。
		ev.Category = KongFPMCategorySuspectNew
	case novelHigh:
		ev.Category = KongFPMCategorySuspectNew
	case f.Verdict == KongFingerprintVerdictMismatch && f.FingerprintDecided != "":
		ev.Category, ev.SwitchedTo = KongFPMCategorySuspectSwitch, kongFPMSwitchTarget(bank, f.Target, f.FingerprintDecided)
	case f.Verdict == KongFingerprintVerdictInconclusive:
		ev.Category = KongFPMCategorySuspectUnsure
	default:
		ev.Category = KongFPMCategoryNormal
	}
	return ev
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

// kongFPMIdentity 是账号对应的上游 ChatGPT 账号标识（不是凭据）。
func kongFPMIdentity(a *Account) string {
	if id := strings.TrimSpace(a.GetCredential("chatgpt_account_id")); id != "" {
		return id
	}
	return strings.TrimSpace(a.GetCredential("organization_id"))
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
