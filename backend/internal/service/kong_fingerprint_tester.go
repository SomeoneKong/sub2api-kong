package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// 账号指纹测试：管理员对单个 codex 协议的 OpenAI 账号主动发起，经账号自己的代理发 1～4 份合并挑战
// （不带任何票），用文本指纹库两层归因，并对照上游回报的模型给出结论。设计见 DESIGN-openai-fingerprint-test.md。
//
// 结果回答的是"这几次挑战观察到了什么"，是相对可比的信号，不是绝对档位判定。每一份的原始回答与整次的
// 结论都落库长期留存，事后只凭库里的记录就能解释当时为什么得出那个结论，换库后也能重算。

const (
	// kongFingerprintRuleVersion 是判定规则的版本，随每次测试落库；改动判定顺序或条件时要加一。
	kongFingerprintRuleVersion = "3"
	// kongFingerprintMinSections 是一份合并回答至少要拆出几道题才计入归因。
	kongFingerprintMinSections = 7
	// kongFingerprintPersistTimeout 是一次落库的期限。落库用独立的 context：管理员断开时已经取得的证据
	// 照样要留下。
	kongFingerprintPersistTimeout = 10 * time.Second
	// kongFingerprintCumulativeTop 是每份结果里附带的累计分布条数。
	kongFingerprintCumulativeTop = 3
)

var (
	ErrKongFingerprintBusy    = errors.New("该账号已有指纹测试在进行")
	ErrKongFingerprintTarget  = errors.New("目标模型不在指纹库的可测范围内")
	ErrKongFingerprintAccount = errors.New("账号不存在、不是走 codex 协议的 OpenAI 账号，或是影子账号 / Agent Identity 账号")
)

// 执行结果与模型结论分开表达：前者说这次测试有没有跑完，后者说跑出来的证据指向什么。
const (
	KongFingerprintExecCompleted = "completed"
	KongFingerprintExecCancelled = "cancelled"
	KongFingerprintExecFailed    = "failed"

	KongFingerprintVerdictMatch        = "match"
	KongFingerprintVerdictMismatch     = "mismatch"
	KongFingerprintVerdictInconclusive = "inconclusive"
)

// 结束原因。
const (
	kongFingerprintEndReportedMismatch = "reported_model_mismatch"
	kongFingerprintEndConfident        = "fingerprint_confident"
	kongFingerprintEndPartsDisagree    = "parts_disagree"
	kongFingerprintEndPartsExhausted   = "parts_exhausted"
	kongFingerprintEndPairUnresolved   = "pair_unresolved"
	kongFingerprintEndCancelled        = "client_cancelled"
	kongFingerprintEndProxyUnavailable = "proxy_unavailable"
	kongFingerprintEndUpstreamStatus   = "upstream_status"
	kongFingerprintEndUpstreamError    = "upstream_error"
	kongFingerprintEndTimeout          = "timeout"
)

// 一份探测留档但不计入归因的原因。
const (
	KongProbeInvalidTruncated       = "truncated"
	KongProbeInvalidRequestFailed   = "request_failed"
	KongProbeInvalidSectionsMissing = "sections_missing"
)

// KongFingerprintProbe 是一份挑战的探测记录，写入 kong_fingerprint_probes。
type KongFingerprintProbe struct {
	VerificationID string
	PartIndex      int
	AccountID      int64
	TargetModel    string
	// VerifyEgress 是这份挑战走的出口：账号的代理（`proxy:<id>`）或直连（`direct`）。
	VerifyEgress string
	ChallengeID  string
	// AnswerText 是这一份的完整回答正文，是归因的完整输入：换库或换规则后凭它重算。
	AnswerText string
	// Digits 是数字指纹时代的列，NOT NULL，文本指纹写空数组。
	Digits []int
	// DigitCount 记拆出的题数。
	DigitCount int
	// Scores 是这一份对各模型的得分（各题之和）。
	Scores map[string]float64
	// SectionScores 是 题名 → 模型 → 得分，说明是哪几道题把结论推向哪边。
	SectionScores map[string]map[string]float64
	// PartAttribution 是这一份自己的第一层归因。
	PartAttribution *string
	// CumProbability 是累计到这一份为止决定结论的那个概率：进入第二层后是第二层的，否则是第一层的。
	CumProbability *float64
	// TemperatureTier 记已计入的有效份数。
	TemperatureTier *int
	// LibraryVersion 标识当时用的指纹库与判定规则。
	LibraryVersion   map[string]any
	ParseValid       bool
	CountedInAverage bool
	InvalidReason    *string
	LatencyMs        *int
	OutputTokens     *int
	// ReportedModel 是上游在这一份响应里回报的模型；空表示没观测到。
	ReportedModel string
	// Novelty 是这一份不像库内任何模型的程度（KongFingerprintBank.Novelty）；拆不出题时为空。
	Novelty *float64
	// CreatedAt 是与数据库 TIMESTAMPTZ 精度对齐（UTC 微秒截断）的落库时刻，确保即时路径与重启重放一致。
	CreatedAt time.Time
}

// 指纹测试的来源，记在 kong_fingerprint_tests.origin。
const (
	KongFingerprintOriginManual  = "manual"
	KongFingerprintOriginGuard   = "guard"
	KongFingerprintOriginMonitor = "monitor"
)

// KongFPReportedMismatchSummary 是开测库下已完成的权威回报名映射摘要（供崩溃恢复精确还原大类）。
type KongFPReportedMismatchSummary struct {
	Raw   string `json:"raw"`
	Kind  string `json:"kind"` // "luna" | "published" | "unknown"
	Model string `json:"model,omitempty"`
}

// KongFPUnreleasedMergeSummary 是开测库下巡测第 9 条未发布合并判据摘要。
type KongFPUnreleasedMergeSummary struct {
	AllValidInUnreleased bool     `json:"all_valid_in_unreleased"`
	CumProb              float64  `json:"cum_prob"`
	Confident            bool     `json:"confident"`
	Hits                 []string `json:"hits"`
}

// KongFPCompletionSummary 随测试收尾落库（context.completion_summary），保证原文缺失或换库重启后仍可完整恢复原始大类。
type KongFPCompletionSummary struct {
	ValidPartCount   int                            `json:"valid_part_count"`
	ReportedMismatch *KongFPReportedMismatchSummary `json:"reported_mismatch,omitempty"`
	NoveltyMedian    *float64                       `json:"novelty_median,omitempty"`
	UnreleasedMerge  *KongFPUnreleasedMergeSummary  `json:"unreleased_merge,omitempty"`
}

// KongFingerprintTestRecord 是一次测试的记录，写入 kong_fingerprint_tests，与各份探测按 VerificationID 关联。
type KongFingerprintTestRecord struct {
	VerificationID string
	AccountID      int64
	TargetModel    string
	ProxyID        *int64
	StartedAt      time.Time
	FinishedAt     time.Time
	Execution      string
	EndReason      string
	Verdict        string
	RuleVersion    string
	// Origin 是发起方（KongFingerprintOrigin*）。
	Origin string
	// Decided 是指纹自己的结论：两层判定给出结论时它指向的候选，回报名对不上时也照记；没给出结论时为空。
	// 对外结果里的 Decided 在回报名对不上时为空，两者口径不同。
	Decided string
	// Context 是发起方在开测时附上的快照，原样落库；可以为空。
	Context map[string]any
	// CompletionSummary 在收尾时合并进 context.completion_summary。
	CompletionSummary *KongFPCompletionSummary
}

// KongFingerprintTestStore 是指纹测试的持久化面（repository/kong_codex_ticket_repo.go）。
type KongFingerprintTestStore interface {
	InsertFingerprintTest(ctx context.Context, rec *KongFingerprintTestRecord) error
	FinishFingerprintTest(ctx context.Context, rec *KongFingerprintTestRecord) error
	InsertFingerprintProbe(ctx context.Context, probe *KongFingerprintProbe) error
}

// KongFingerprintAccountLoader 读账号当前的配置。
type KongFingerprintAccountLoader interface {
	GetByID(ctx context.Context, id int64) (*Account, error)
}

// KongFingerprintTarget 是一个可选的目标模型。
type KongFingerprintTarget struct {
	Model       string `json:"model"`
	DisplayName string `json:"display_name"`
}

// KongFingerprintCandidateView 是一个候选与它的概率。第一层里难分的一对合并成一个候选，
// Model 写作 `<模型>|<模型>`。
type KongFingerprintCandidateView struct {
	Model       string  `json:"model"`
	DisplayName string  `json:"display_name"`
	Probability float64 `json:"probability"`
}

// KongFingerprintTestEvent 是推给管理端的一条进度事件。
type KongFingerprintTestEvent struct {
	// Type 是 started / part_started / part / done。
	Type        string                     `json:"type"`
	TestID      string                     `json:"test_id,omitempty"`
	TargetModel string                     `json:"target_model,omitempty"`
	MaxParts    int                        `json:"max_parts,omitempty"`
	Part        *KongFingerprintTestPart   `json:"part,omitempty"`
	Result      *KongFingerprintTestResult `json:"result,omitempty"`
}

// KongFingerprintTestPart 是一份挑战的结果。
type KongFingerprintTestPart struct {
	Index         int    `json:"index"`
	ChallengeID   string `json:"challenge_id"`
	StatusCode    int    `json:"status_code,omitempty"`
	Error         string `json:"error,omitempty"`
	ReportedModel string `json:"reported_model,omitempty"`
	// SectionCount 是从回答里拆出的题数。
	SectionCount  int    `json:"section_count"`
	Valid         bool   `json:"valid"`
	InvalidReason string `json:"invalid_reason,omitempty"`
	// Attribution 是这一份**自己**在第一层最像的候选；Cumulative 是累计到这一份为止的第一层分布（前几名）；
	// Pair 是进入第二层后难分的一对各自的概率。
	Attribution  string                         `json:"attribution,omitempty"`
	Cumulative   []KongFingerprintCandidateView `json:"cumulative,omitempty"`
	Pair         []KongFingerprintCandidateView `json:"pair,omitempty"`
	LatencyMs    int                            `json:"latency_ms,omitempty"`
	TextFirstMs  *int                           `json:"text_first_ms,omitempty"`
	OutputTokens *int                           `json:"output_tokens,omitempty"`
}

// KongFingerprintTestResult 是整次测试的结论。
type KongFingerprintTestResult struct {
	Execution string `json:"execution"`
	EndReason string `json:"end_reason"`
	Detail    string `json:"detail,omitempty"`
	Verdict   string `json:"verdict,omitempty"`
	// Decided 是指纹结论指向的候选；第二层分不清时是难分的那一对。
	Decided       string                         `json:"decided,omitempty"`
	Parts         int                            `json:"parts"`
	Candidates    []KongFingerprintCandidateView `json:"candidates,omitempty"`
	Pair          []KongFingerprintCandidateView `json:"pair,omitempty"`
	FamilyMembers []string                       `json:"family_members,omitempty"`
	FamilyRanking []KongFingerprintCandidateView `json:"family_ranking,omitempty"`
	FamilyNote    string                         `json:"family_note,omitempty"`
	// PersistError 非空表示有证据没写进库：结论照常给出，但事后读库还原不全。
	PersistError string `json:"persist_error,omitempty"`
}

// KongFingerprintTester 执行账号指纹测试。
type KongFingerprintTester struct {
	accounts KongFingerprintAccountLoader
	upstream KongFingerprintUpstream
	store    KongFingerprintTestStore
	// banks 是与巡测、哨兵共用的指纹库句柄；每次测试在开测时取一份现行库。
	banks *KongFingerprintBanks
	// running 按账号互斥：每份挑战都是一次真实的上游请求，重复点击会白白消耗额度。
	running sync.Map
	now     func() time.Time
	newID   func() string
}

// NewKongFingerprintTester 创建指纹测试服务。
func NewKongFingerprintTester(banks *KongFingerprintBanks, accounts KongFingerprintAccountLoader, upstream KongFingerprintUpstream,
	store KongFingerprintTestStore) *KongFingerprintTester {
	return &KongFingerprintTester{
		accounts: accounts, upstream: upstream, store: store, banks: banks,
		now: time.Now, newID: func() string { return uuid.NewString() },
	}
}

// Banks 是指纹库句柄（换库与状态用）。
func (t *KongFingerprintTester) Banks() *KongFingerprintBanks {
	return t.banks
}

// Targets 返回可选的目标模型：现行库里除未发布类以外的模型。
func (t *KongFingerprintTester) Targets() []KongFingerprintTarget {
	bank := t.banks.Current()
	out := make([]KongFingerprintTarget, 0, len(bank.Models))
	for _, m := range bank.Models {
		if bank.CanTarget(m) {
			out = append(out, KongFingerprintTarget{Model: m, DisplayName: bank.DisplayName(m)})
		}
	}
	return out
}

// KongFingerprintRun 是一次已通过校验、占住了账号的测试。必须调用 Execute，它会在结束时释放账号。
type KongFingerprintRun struct {
	t           *KongFingerprintTester
	bank        *KongFingerprintBank
	account     *Account
	model       string
	origin      string
	id          string
	context     map[string]any
	preInserted bool
	preStarted  time.Time
	summary     KongFingerprintRunSummary
}

// KongFingerprintRunSummary 是 Execute 结束后整次测试的证据摘要，给巡测归类用。
type KongFingerprintRunSummary struct {
	TestID    string
	StartedAt time.Time
	// Result 是推给管理端的同一份结论；Execute 没走到收尾时为 nil。
	Result *KongFingerprintTestResult
	// FingerprintDecided 同 KongFingerprintTestRecord.Decided。
	FingerprintDecided string
	Parts              []KongFingerprintRunPart
	CompletionSummary  *KongFPCompletionSummary
	// FinishPersisted 为 false 时，FinishedRecord 保存完整收尾字段供巡测在归类事务中同事务补齐。
	FinishPersisted bool
	FinishedRecord  *KongFingerprintTestRecord
}

// KongFingerprintRunPart 是一份挑战的摘要。
type KongFingerprintRunPart struct {
	PartIndex     int
	CreatedAt     time.Time
	AnswerText    string
	ReportedModel string
	// Valid 表示这一份计入了归因（拆出的题够数）。
	Valid   bool
	Novelty *float64
	// Attribution 是这一份回答在第一层最像的类，Scores 是这一份对各模型的得分（有效份非空）。
	Attribution string
	Scores      map[string]float64
	// Persisted 表示该份探测记录已明确写入数据库；未知/失败为 false。
	Persisted bool
	// TextFirstMs 是收到第一段正文的时刻、LatencyMs 是整份的耗时，都从发出请求算起；没收到正文时 TextFirstMs 为空。
	TextFirstMs *int
	LatencyMs   int
}

// Begin 是管理后台发起的测试，见 BeginFor。
func (t *KongFingerprintTester) Begin(ctx context.Context, accountID int64, model string) (*KongFingerprintRun, error) {
	return t.BeginFor(ctx, accountID, model, KongFingerprintOriginManual)
}

// BeginFor 校验目标与账号并占住账号，origin 是发起方。账号与指纹库在执行环境里都只取这一次：中途改了账号或代理、换了库，
// 都不影响进行中的测试——目标校验、评分、两层判定、novelty 与写进记录的库版本用的是同一份库。库在占住账号之后才取：
// 等账号的这段时间里换了库，按换后的库校验目标、开测。
//
// 影子账号没有自己的凭据（读母账号的），测它的母账号即可。Agent Identity 账号不持有 access token，每个
// 请求都要现场签名，签名流程会登记或恢复 task、改动账号状态，所以不在测试范围内。
func (t *KongFingerprintTester) BeginFor(ctx context.Context, accountID int64, model, origin string) (*KongFingerprintRun, error) {
	model = strings.TrimSpace(model)
	if !t.banks.Current().CanTarget(model) {
		return nil, ErrKongFingerprintTarget // 快速拒绝；占住账号后还要按那时的库再核一次
	}
	account, err := t.accounts.GetByID(ctx, accountID)
	if err != nil || account == nil || !account.IsOpenAIOAuthLike() || account.IsShadow() || account.IsOpenAIAgentIdentity() {
		return nil, ErrKongFingerprintAccount
	}
	if _, busy := t.running.LoadOrStore(account.ID, struct{}{}); busy {
		return nil, ErrKongFingerprintBusy
	}
	bank := t.banks.Current()
	if !bank.CanTarget(model) {
		t.running.Delete(account.ID)
		return nil, ErrKongFingerprintTarget
	}
	return &KongFingerprintRun{t: t, bank: bank, account: account, model: model, origin: origin, id: t.newID()}, nil
}

// ID 是这次测试的 verification_id，开测前就已确定。
func (r *KongFingerprintRun) ID() string { return r.id }

// Account 是开测时读到的账号。
func (r *KongFingerprintRun) Account() *Account { return r.account }

// Bank 是这次测试用的指纹库（开测时的现行库）。
func (r *KongFingerprintRun) Bank() *KongFingerprintBank { return r.bank }

// SetContext 在 Execute 之前附上开测快照，随测试行一起落库。
func (r *KongFingerprintRun) SetContext(c map[string]any) { r.context = c }

func kongNormTime(t time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return t.UTC().Truncate(time.Microsecond)
}

// BuildInitialRecord 构造开测时的初始测试记录（供巡测在开测事务中与时隙绑定同事务原子写入）。
func (r *KongFingerprintRun) BuildInitialRecord(startedAt time.Time) *KongFingerprintTestRecord {
	return &KongFingerprintTestRecord{
		VerificationID: r.id, AccountID: r.account.ID, TargetModel: r.model,
		ProxyID: kongCopyInt64Ptr(r.account.ProxyID), StartedAt: kongNormTime(startedAt), RuleVersion: kongFingerprintRuleVersion,
		Origin: r.origin, Context: kongFingerprintTestContext(r.account, r.context),
	}
}

// MarkPreInserted 声明初始测试行已在开测原子事务中落盘，Execute 不再重复 InsertFingerprintTest。
func (r *KongFingerprintRun) MarkPreInserted(startedAt time.Time) {
	r.preInserted = true
	r.preStarted = startedAt
}

// Summary 是 Execute 结束后的证据摘要。
func (r *KongFingerprintRun) Summary() KongFingerprintRunSummary { return r.summary }

// kongFingerprintState 是一次执行过程中的累计状态。
type kongFingerprintState struct {
	// valid 是各份有效回答的得分。
	valid        []map[string]float64
	decision     kongTextDecision
	parts        int
	persistError string
}

// Abort 不执行、放弃执行权（取得执行权之后发现不该测时用）。
func (r *KongFingerprintRun) Abort() { r.t.running.Delete(r.account.ID) }

// Execute 逐份发挑战、落证据、推进度，直到命中判定规则、份数用完、失败或被取消。ctx 取消（管理员断开）
// 时正在进行的那一份立即中止，已完成的份已经落库。
func (r *KongFingerprintRun) Execute(ctx context.Context, emit func(KongFingerprintTestEvent)) {
	t := r.t
	defer t.running.Delete(r.account.ID)

	bank := r.bank
	startedAt := kongNormTime(t.now())
	if r.preInserted && !r.preStarted.IsZero() {
		startedAt = kongNormTime(r.preStarted)
	}
	rec := r.BuildInitialRecord(startedAt)
	r.summary = KongFingerprintRunSummary{TestID: rec.VerificationID, StartedAt: rec.StartedAt}
	st := &kongFingerprintState{}
	if !r.preInserted {
		st.notePersist(t.persist(func(pctx context.Context) error { return t.store.InsertFingerprintTest(pctx, rec) }))
	}
	emit(KongFingerprintTestEvent{Type: "started", TestID: rec.VerificationID, TargetModel: r.model, MaxParts: bank.MaxParts()})

	finish := func(execution, reason, detail, verdict string) {
		rec.Execution, rec.EndReason, rec.Verdict, rec.FinishedAt = execution, reason, verdict, kongNormTime(t.now())
		if st.decision.Verdict != "" {
			rec.Decided = st.decision.Decided
		}
		summary := kongBuildCompletionSummary(bank, r.model, r.summary.Parts)
		rec.CompletionSummary = summary
		finishErr := t.persist(func(pctx context.Context) error { return t.store.FinishFingerprintTest(pctx, rec) })
		st.notePersist(finishErr)
		result := &KongFingerprintTestResult{
			Execution: execution, EndReason: reason, Detail: detail, Verdict: verdict,
			Parts: st.parts, PersistError: st.persistError,
			Candidates: kongFingerprintCandidates(bank, st.decision.Level1, 0), Pair: kongFingerprintCandidates(bank, st.decision.Pair, 0),
		}
		if execution == KongFingerprintExecCompleted && reason != kongFingerprintEndReportedMismatch {
			result.Decided = st.decision.Decided
			if fname, ok := bank.ParseFamilyClass(result.Decided); ok {
				fam, _ := bank.UnreleasedFamily(fname)
				result.FamilyMembers = append([]string(nil), fam.Members...)
				result.FamilyRanking = bank.FamilySinglePartRanking(fname, st.valid)
				result.FamilyNote = "单次测试仅供参考，不作为子版本定论"
			}
		}
		slog.Info("kong fingerprint: 指纹测试结束", "account_id", r.account.ID, "target_model", r.model,
			"test_id", rec.VerificationID, "origin", r.origin, "execution", execution, "end_reason", reason, "verdict", verdict,
			"decided", result.Decided, "parts", st.parts)
		recCopy := *rec
		r.summary.Result = result
		r.summary.FingerprintDecided = rec.Decided
		r.summary.CompletionSummary = summary
		r.summary.FinishPersisted = finishErr == nil
		r.summary.FinishedRecord = &recCopy
		emit(KongFingerprintTestEvent{Type: "done", TestID: rec.VerificationID, Result: result})
	}

	proxyURL, err := t.upstream.ResolveProxyURL(ctx, r.account.ProxyID)
	if err != nil {
		// 读代理的请求随管理员断开一起被取消时，那是取消，不是代理不可用。
		if ctx.Err() != nil {
			finish(KongFingerprintExecCancelled, kongFingerprintEndCancelled, "", "")
			return
		}
		finish(KongFingerprintExecFailed, kongFingerprintEndProxyUnavailable, err.Error(), "")
		return
	}
	egress := kongFingerprintEgress(r.account.ProxyID)
	challenge := bank.Challenge
	for i := 0; i < bank.MaxParts(); i++ {
		if ctx.Err() != nil {
			finish(KongFingerprintExecCancelled, kongFingerprintEndCancelled, "", "")
			return
		}
		emit(KongFingerprintTestEvent{Type: "part_started", TestID: rec.VerificationID,
			Part: &KongFingerprintTestPart{Index: i + 1, ChallengeID: challenge.ID}})
		answer, runErr := t.upstream.RunChallenge(ctx, r.account, proxyURL, r.model, challenge)
		st.parts++
		probe := &KongFingerprintProbe{
			VerificationID: rec.VerificationID, PartIndex: i + 1, AccountID: r.account.ID, TargetModel: r.model,
			VerifyEgress: egress, ChallengeID: challenge.ID, Digits: []int{}, LibraryVersion: bank.Version(),
		}
		part := &KongFingerprintTestPart{Index: i + 1, ChallengeID: challenge.ID}
		if answer != nil {
			// 即使这一份最终不可用，也先把原始回答留下来；拆得出题就算 novelty（断流、超时留下的半份也算）。
			probe.AnswerText = answer.Text
			probe.LatencyMs, probe.OutputTokens, probe.ReportedModel = kongIntPtr(answer.LatencyMs), answer.OutputTokens, answer.ReportedModel
			part.StatusCode, part.LatencyMs, part.OutputTokens, part.ReportedModel = answer.StatusCode, answer.LatencyMs, answer.OutputTokens, answer.ReportedModel
			part.TextFirstMs = answer.TextFirstMs
			if novelty, ok := bank.Novelty(answer.Text); ok {
				probe.Novelty = &novelty
			}
		}

		// 规则 1：这一份请求失败（发送失败、上游非 2xx、超时）或被取消，测试到此为止。
		cancelled := ctx.Err() != nil
		failed := answer == nil || answer.StatusCode >= 400 || errors.Is(runErr, context.DeadlineExceeded)
		if cancelled || failed {
			reason := KongProbeInvalidRequestFailed
			probe.InvalidReason = &reason
			if runErr != nil {
				part.Error = runErr.Error()
			}
			probe.CreatedAt = kongNormTime(t.now())
			probeErr := t.persist(func(pctx context.Context) error { return t.store.InsertFingerprintProbe(pctx, probe) })
			st.notePersist(probeErr)
			r.summary.Parts = append(r.summary.Parts, KongFingerprintRunPart{
				PartIndex: probe.PartIndex, CreatedAt: probe.CreatedAt, AnswerText: probe.AnswerText,
				ReportedModel: probe.ReportedModel, Novelty: probe.Novelty, Persisted: probeErr == nil,
			})
			emit(KongFingerprintTestEvent{Type: "part", TestID: rec.VerificationID, Part: part})
			switch {
			case cancelled:
				finish(KongFingerprintExecCancelled, kongFingerprintEndCancelled, "", "")
			case errors.Is(runErr, context.DeadlineExceeded):
				finish(KongFingerprintExecFailed, kongFingerprintEndTimeout, part.Error, "")
			case answer != nil:
				finish(KongFingerprintExecFailed, kongFingerprintEndUpstreamStatus, part.Error, "")
			default:
				finish(KongFingerprintExecFailed, kongFingerprintEndUpstreamError, part.Error, "")
			}
			return
		}

		if runErr != nil {
			// 2xx 之后读流出错：正文不完整，这一份用掉了、但不计入归因；回报的模型照样作数。
			reason := KongProbeInvalidTruncated
			probe.InvalidReason = &reason
			part.Error = runErr.Error()
		} else {
			kongFingerprintTakeAnswer(bank, st, probe, answer.Text)
		}
		// 无论这一份有没有计入，份数都用掉了：用完时要据此收尾。
		st.decision = bank.Decide(st.valid, st.parts, r.model)
		if n := len(st.valid); n > 0 {
			probe.TemperatureTier = kongIntPtr(n)
			probe.CumProbability = kongFingerprintDecidingProbability(st.decision)
		}
		probe.CreatedAt = kongNormTime(t.now())
		probeErr := t.persist(func(pctx context.Context) error { return t.store.InsertFingerprintProbe(pctx, probe) })
		st.notePersist(probeErr)
		var attribution string
		if probe.PartAttribution != nil {
			attribution = *probe.PartAttribution
		}
		var scores map[string]float64
		if probe.CountedInAverage && len(probe.Scores) > 0 {
			scores = make(map[string]float64, len(probe.Scores))
			for k, v := range probe.Scores {
				scores[k] = v
			}
		}
		r.summary.Parts = append(r.summary.Parts, KongFingerprintRunPart{
			PartIndex: probe.PartIndex, CreatedAt: probe.CreatedAt, AnswerText: probe.AnswerText,
			ReportedModel: probe.ReportedModel, Valid: probe.CountedInAverage, Novelty: probe.Novelty,
			Attribution: attribution, Scores: scores, Persisted: probeErr == nil,
			TextFirstMs: part.TextFirstMs, LatencyMs: part.LatencyMs})
		part.SectionCount, part.Valid = probe.DigitCount, probe.CountedInAverage
		if probe.InvalidReason != nil {
			part.InvalidReason = *probe.InvalidReason
		}
		if probe.PartAttribution != nil {
			part.Attribution = *probe.PartAttribution
		}
		part.Cumulative = kongFingerprintCandidates(bank, st.decision.Level1, kongFingerprintCumulativeTop)
		part.Pair = kongFingerprintCandidates(bank, st.decision.Pair, 0)
		emit(KongFingerprintTestEvent{Type: "part", TestID: rec.VerificationID, Part: part})

		// 规则 2：上游回报了模型名且与目标对不上。没回报不算对不上，只是少一项证据。
		if answer.ReportedModel != "" && !kongModelSnapshotMatch(r.model, answer.ReportedModel) {
			finish(KongFingerprintExecCompleted, kongFingerprintEndReportedMismatch,
				fmt.Sprintf("上游回报 %s", answer.ReportedModel), KongFingerprintVerdictMismatch)
			return
		}
		// 规则 3～8：两层判定（kongTextDecision）。
		if d := st.decision; d.Verdict != "" {
			detail := ""
			if d.Reason == kongFingerprintEndPairUnresolved {
				detail = fmt.Sprintf("%s 与 %s 之一，分不清是哪一个", bank.Group[0], bank.Group[1])
			} else if d.Decided != "" {
				detail = "指纹判为 " + bank.DisplayName(d.Decided)
			}
			finish(KongFingerprintExecCompleted, d.Reason, detail, d.Verdict)
			return
		}
	}
	// 份数用完时 Decide 必然给出结论，走到这里说明判定规则有缺口，按判不准收尾。
	finish(KongFingerprintExecCompleted, kongFingerprintEndPartsExhausted, "", KongFingerprintVerdictInconclusive)
}

// kongFingerprintTakeAnswer 给一份完整回答打分、回填该份的观测字段；拆出的题够数时计入归因。
func kongFingerprintTakeAnswer(bank *KongFingerprintBank, st *kongFingerprintState, probe *KongFingerprintProbe, text string) {
	scored := bank.ScoreAnswer(text)
	probe.DigitCount = scored.SectionCount
	if scored.SectionCount > 0 {
		probe.Scores, probe.SectionScores = scored.Scores, scored.Sections
	}
	if scored.SectionCount < kongFingerprintMinSections {
		reason := KongProbeInvalidSectionsMissing
		probe.InvalidReason = &reason
		return
	}
	probe.ParseValid, probe.CountedInAverage = true, true
	attribution := bank.PartAttribution(scored.Scores)
	probe.PartAttribution = &attribution
	st.valid = append(st.valid, scored.Scores)
}

// kongFingerprintTestContext 是测试行的 context：开测时账号的套餐、订阅期末与是否可调度（各来源都记），再并上发起方附的内容
// （巡测的准入快照、时隙等）。
func kongFingerprintTestContext(account *Account, extra map[string]any) map[string]any {
	c := map[string]any{
		"plan_type":               account.GetCredential("plan_type"),
		"subscription_expires_at": account.GetCredential("subscription_expires_at"),
		"schedulable":             account.Schedulable,
	}
	for k, v := range extra {
		c[k] = v
	}
	return c
}

// kongFingerprintDecidingProbability 是决定结论的那个概率：进入第二层后取这一对里较高的，否则取第一层最高者。
func kongFingerprintDecidingProbability(d kongTextDecision) *float64 {
	var p float64
	switch {
	case len(d.Pair) == 2:
		p = math.Max(d.Pair[0].Probability, d.Pair[1].Probability)
	case len(d.Level1) > 0:
		p = kongTextTop(d.Level1).Probability
	default:
		return nil
	}
	return &p
}

func (st *kongFingerprintState) notePersist(err error) {
	if err != nil && st.persistError == "" {
		st.persistError = err.Error()
	}
}

// persist 用独立于请求的短期限 context 落库：管理员断开时已经取得的证据照样要留下。
func (t *KongFingerprintTester) persist(fn func(context.Context) error) error {
	if t.store == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), kongFingerprintPersistTimeout)
	defer cancel()
	if err := fn(ctx); err != nil {
		slog.Warn("kong fingerprint: 指纹测试证据落库失败", "error", err)
		return err
	}
	return nil
}

// kongFingerprintCandidates 按概率从高到低列出候选；limit 为 0 表示全部。
func kongFingerprintCandidates(bank *KongFingerprintBank, classes []kongTextClassProb, limit int) []KongFingerprintCandidateView {
	if len(classes) == 0 {
		return nil
	}
	out := make([]KongFingerprintCandidateView, 0, len(classes))
	for _, c := range classes {
		out = append(out, KongFingerprintCandidateView{Model: c.Class, DisplayName: bank.DisplayName(c.Class), Probability: c.Probability})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Probability > out[j].Probability })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// kongModelSnapshotMatch 判定 reported 是不是 base 这个模型（含它的快照版本）。
//
// 规则：大小写无关地相等，或者 reported 去掉 `base-` 前缀后**以数字开头**。后缀容错是必需的：实测存在
// `gpt-5.4-mini` → `gpt-5.4-mini-2026-03-17` 这种回报。而"后缀必须以数字开头"把容错限制在快照与日期上：
// 纯前缀匹配会让 `gpt-6` 吞掉 `gpt-6-astra`、让 `gpt-5.6-sol` 吞掉 `gpt-5.6-sol-mini`——那都是另一个模型。
func kongModelSnapshotMatch(base, reported string) bool {
	if strings.EqualFold(base, reported) {
		return true
	}
	prefix := base + "-"
	if len(reported) <= len(prefix) || !strings.EqualFold(reported[:len(prefix)], prefix) {
		return false
	}
	return reported[len(prefix)] >= '0' && reported[len(prefix)] <= '9'
}

// kongFingerprintEgress 是探测记录里的出口标识。
func kongFingerprintEgress(proxyID *int64) string {
	if proxyID == nil {
		return "direct"
	}
	return fmt.Sprintf("proxy:%d", *proxyID)
}

func kongCopyInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	out := *v
	return &out
}

// kongBuildCompletionSummary 按开测库生成完整收尾摘要，保证原文缺失或换库重启后仍可 100% 恢复巡测大类。
func kongBuildCompletionSummary(bank *KongFingerprintBank, target string, parts []KongFingerprintRunPart) *KongFPCompletionSummary {
	sum := &KongFPCompletionSummary{}
	novelties := make([]float64, 0, len(parts))
	for _, p := range parts {
		if p.ReportedModel != "" && sum.ReportedMismatch == nil && !kongModelSnapshotMatch(target, p.ReportedModel) {
			known := kongFPMLibraryModel(bank, p.ReportedModel)
			rm := &KongFPReportedMismatchSummary{Raw: p.ReportedModel}
			switch {
			case kongGuardLunaModels[known]:
				rm.Kind, rm.Model = "luna", known
			case known != "":
				rm.Kind, rm.Model = "published", known
			default:
				rm.Kind = "unknown"
			}
			sum.ReportedMismatch = rm
		}
		if p.Valid {
			sum.ValidPartCount++
			if p.Novelty != nil {
				novelties = append(novelties, *p.Novelty)
			}
		}
	}
	if len(novelties) > 0 {
		med := kongFPMMedian(novelties)
		sum.NoveltyMedian = &med
	}
	if sum.ValidPartCount > 0 && bank != nil && len(bank.Unreleased()) > 0 {
		sum.UnreleasedMerge = kongComputeUnreleasedMerge(bank, target, parts)
	} else {
		sum.UnreleasedMerge = &KongFPUnreleasedMergeSummary{Hits: []string{}}
	}
	return sum
}

// kongComputeUnreleasedMerge 计算开测库下的未发布合并判据（独立未发布类 ∪ 未发布家族，展开具体成员去重求和）。
// 只要所有有效份得分完整，即使部分份未落入未发布集合，仍独立计算 cum_prob、confident 与 hits，真实保留 all_valid_in_unreleased。
func kongComputeUnreleasedMerge(bank *KongFingerprintBank, target string, parts []KongFingerprintRunPart) *KongFPUnreleasedMergeSummary {
	unreleasedConcrete := make(map[string]bool, len(bank.Unreleased()))
	for _, m := range bank.Unreleased() {
		unreleasedConcrete[m] = true
	}
	if len(unreleasedConcrete) == 0 || target == "" || unreleasedConcrete[target] {
		return &KongFPUnreleasedMergeSummary{Hits: []string{}}
	}
	allValidInUnreleased := true
	seenHits := make(map[string]bool)
	var cum map[string]float64
	validCount := 0
	scoresComplete := true
	for _, p := range parts {
		if !p.Valid {
			continue
		}
		validCount++
		_, isFam := bank.ParseFamilyClass(p.Attribution)
		isIndep := unreleasedConcrete[p.Attribution] && bank.FamilyOfMember(p.Attribution) == ""
		if !isFam && !isIndep {
			allValidInUnreleased = false
		} else {
			seenHits[p.Attribution] = true
		}
		if len(p.Scores) == 0 {
			scoresComplete = false
			continue
		}
		if cum == nil {
			cum = make(map[string]float64, len(p.Scores))
			for m, v := range p.Scores {
				if !kongTextFinite(v) {
					scoresComplete = false
					break
				}
				cum[m] = v
			}
		} else {
			if len(p.Scores) != len(cum) {
				scoresComplete = false
				continue
			}
			for m, v := range p.Scores {
				if _, exists := cum[m]; !exists || !kongTextFinite(v) {
					scoresComplete = false
					break
				}
				cum[m] += v
			}
		}
	}
	if validCount == 0 {
		return &KongFPUnreleasedMergeSummary{Hits: []string{}}
	}
	hits := make([]string, 0, len(seenHits))
	for h := range seenHits {
		hits = append(hits, h)
	}
	sort.Strings(hits)
	if !scoresComplete || len(cum) == 0 {
		return &KongFPUnreleasedMergeSummary{AllValidInUnreleased: allValidInUnreleased, Hits: hits}
	}
	for _, m := range bank.Models {
		if _, ok := cum[m]; !ok {
			return &KongFPUnreleasedMergeSummary{AllValidInUnreleased: allValidInUnreleased, Hits: hits}
		}
	}
	top := math.Inf(-1)
	for _, m := range bank.Models {
		if cum[m] > top {
			top = cum[m]
		}
	}
	var total, unrelW float64
	for _, m := range bank.Models {
		w := math.Exp(bank.beta1 * (cum[m] - top))
		total += w
		if unreleasedConcrete[m] {
			unrelW += w
		}
	}
	if total <= 0 || !kongTextFinite(total) {
		return &KongFPUnreleasedMergeSummary{AllValidInUnreleased: allValidInUnreleased, Hits: hits}
	}
	cumProb := unrelW / total
	return &KongFPUnreleasedMergeSummary{
		AllValidInUnreleased: allValidInUnreleased,
		CumProb:              cumProb,
		Confident:            cumProb >= bank.tau,
		Hits:                 hits,
	}
}
