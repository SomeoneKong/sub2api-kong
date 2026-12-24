//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// ---- 测试替身 ----

type kongFPMFakeClock struct{ t time.Time }

func (c *kongFPMFakeClock) now() time.Time          { return c.t }
func (c *kongFPMFakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

type kongFPMFakeAccounts struct{ byID map[int64]*Account }

func (f *kongFPMFakeAccounts) ListByPlatform(_ context.Context, _ string) ([]Account, error) {
	out := make([]Account, 0, len(f.byID))
	for _, a := range f.byID {
		out = append(out, *a)
	}
	return out, nil
}

func (f *kongFPMFakeAccounts) GetByID(_ context.Context, id int64) (*Account, error) {
	if a := f.byID[id]; a != nil {
		c := *a
		return &c, nil
	}
	return nil, errors.New("not found")
}

type kongFPMFakeQuota struct {
	usage func(a *Account) (*OpenAIQuotaUsage, error)
	calls map[int64]int
}

func (f *kongFPMFakeQuota) Read(_ context.Context, a *Account) (*OpenAIQuotaUsage, error) {
	if f.calls == nil {
		f.calls = map[int64]int{}
	}
	f.calls[a.ID]++
	return f.usage(a)
}

// kongFPMFakeRun 是一次假的测试：summary 由测试给定。
type kongFPMFakeRun struct {
	id      string
	model   string
	account *Account
	summary KongFingerprintRunSummary
	context map[string]any
	tester  *kongFPMFakeTester
}

func (r *kongFPMFakeRun) Account() *Account { return r.account }

func (r *kongFPMFakeRun) Bank() *KongFingerprintBank { return r.tester.bank }

func (r *kongFPMFakeRun) ID() string                         { return r.id }
func (r *kongFPMFakeRun) SetContext(c map[string]any)        { r.context = c }
func (r *kongFPMFakeRun) BuildInitialRecord(startedAt time.Time) *KongFingerprintTestRecord {
	return &KongFingerprintTestRecord{
		VerificationID: r.id, AccountID: r.account.ID, TargetModel: r.model,
		StartedAt: startedAt, RuleVersion: kongFingerprintRuleVersion, Origin: KongFingerprintOriginMonitor,
		Context: r.context,
	}
}
func (r *kongFPMFakeRun) MarkPreInserted(time.Time)          {}
func (r *kongFPMFakeRun) Summary() KongFingerprintRunSummary { return r.summary }
func (r *kongFPMFakeRun) Abort()                             { r.tester.aborted++ }
func (r *kongFPMFakeRun) Execute(context.Context, func(KongFingerprintTestEvent)) {
	if r.tester.onExecute != nil {
		r.tester.onExecute(r)
	}
	r.tester.runs = append(r.tester.runs, r)
}

type kongFPMFakeTester struct {
	// bank 是开测时取到的库（真的测试器取现行库）。
	bank      *KongFingerprintBank
	clock     *kongFPMFakeClock
	accounts  *kongFPMFakeAccounts
	busy      map[int64]bool
	next      func(accountID int64, model string) KongFingerprintRunSummary
	onExecute func(r *kongFPMFakeRun)
	runs      []*kongFPMFakeRun
	aborted   int
	seq       int
}

func (t *kongFPMFakeTester) BeginFor(ctx context.Context, accountID int64, model, origin string) (kongFPMRun, error) {
	if origin != KongFingerprintOriginMonitor {
		return nil, errors.New("巡测必须标来源 monitor")
	}
	if t.busy[accountID] {
		return nil, ErrKongFingerprintBusy
	}
	if _, ok := ctx.Deadline(); !ok {
		return nil, errors.New("取执行权要带期限")
	}
	// 与真的测试器一样在取执行权时重新读账号。
	account, err := t.accounts.GetByID(context.Background(), accountID)
	if err != nil {
		return nil, ErrKongFingerprintAccount
	}
	t.seq++
	id := "test-" + string(rune('a'+t.seq%26)) + time.Duration(t.seq).String()
	s := t.next(accountID, model)
	s.TestID, s.StartedAt = id, t.clock.now()
	return &kongFPMFakeRun{id: id, model: model, account: account, summary: s, tester: t}, nil
}

type kongFPMFakeStore struct {
	loaded          KongFPMLoaded
	pending         []KongFPMStoredTest
	episodeTests    map[string][]KongFPMReplayTest
	existingIDs     map[string]bool
	classifiedIDs   map[string]bool
	storedEpisodes  map[string]KongFPMEpisode
	testProbes      map[string][]KongFPMReplayPart
	interruptedVIDs map[string]bool
	fail            bool
	failOn          func(b *KongFPMBatch) bool
	failAfterCommit func(b *KongFPMBatch) bool
	failEpTests     bool
	failEpIDs       map[string]bool
	failTestExists  bool
	failListProbes  bool
	failIsClass     bool
	failLoadEp      bool
	failMarkInt     bool
	markedInterrupt int
	batches         []*KongFPMBatch
}

func (s *kongFPMFakeStore) LoadMonitorState(context.Context) (*KongFPMLoaded, error) {
	l := s.loaded
	return &l, nil
}

func (s *kongFPMFakeStore) UnclassifiedMonitorTests(context.Context) ([]KongFPMStoredTest, error) {
	return s.pending, nil
}

func (s *kongFPMFakeStore) SaveMonitorBatch(_ context.Context, b *KongFPMBatch) error {
	if s.fail || s.failOn != nil && s.failOn(b) {
		return errors.New("db down")
	}
	if b.InitTest != nil {
		if s.existingIDs == nil {
			s.existingIDs = map[string]bool{}
		}
		s.existingIDs[b.InitTest.VerificationID] = true
	}
	if len(b.Classifications) > 0 {
		if s.classifiedIDs == nil {
			s.classifiedIDs = map[string]bool{}
		}
		for vid := range b.Classifications {
			s.classifiedIDs[vid] = true
		}
	}
	if len(b.Episodes) > 0 {
		if s.storedEpisodes == nil {
			s.storedEpisodes = map[string]KongFPMEpisode{}
		}
		for _, ep := range b.Episodes {
			s.storedEpisodes[ep.ID] = kongFPMCloneEpisode(ep)
		}
	}
	s.batches = append(s.batches, b)
	if s.failAfterCommit != nil && s.failAfterCommit(b) {
		return errors.New("commit response lost")
	}
	return nil
}

func (s *kongFPMFakeStore) EpisodeTests(ctx context.Context, episodeID string, _ int64, _ string, since time.Time) ([]KongFPMReplayTest, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.failEpTests || s.failEpIDs[episodeID] {
		return nil, errors.New("episode tests read failed")
	}
	var out []KongFPMReplayTest
	for _, t := range s.episodeTests[episodeID] {
		if !t.StartedAt.Before(since) {
			out = append(out, t)
		}
	}
	return out, nil
}

func (s *kongFPMFakeStore) TestExists(ctx context.Context, verificationID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if s.failTestExists {
		return false, errors.New("test exists read failed")
	}
	return s.existingIDs[verificationID], nil
}

func (s *kongFPMFakeStore) ListTestProbes(ctx context.Context, verificationID string) ([]KongFPMReplayPart, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.failListProbes {
		return nil, errors.New("list probes failed")
	}
	return append([]KongFPMReplayPart(nil), s.testProbes[verificationID]...), nil
}

func (s *kongFPMFakeStore) LoadEpisode(ctx context.Context, episodeID string) (*KongFPMEpisode, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.failLoadEp {
		return nil, errors.New("load episode failed")
	}
	if ep, ok := s.storedEpisodes[episodeID]; ok {
		cp := kongFPMCloneEpisode(ep)
		return &cp, nil
	}
	return nil, nil
}

func (s *kongFPMFakeStore) IsTestClassified(ctx context.Context, verificationID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if s.failIsClass {
		return false, errors.New("is classified failed")
	}
	return s.classifiedIDs[verificationID], nil
}

func (s *kongFPMFakeStore) MarkInterruptedMonitorTests(ctx context.Context, _ time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.markedInterrupt++
	return nil
}

func (s *kongFPMFakeStore) MarkInterruptedMonitorTest(ctx context.Context, vid string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.failMarkInt {
		return errors.New("mark interrupted failed")
	}
	if s.interruptedVIDs == nil {
		s.interruptedVIDs = map[string]bool{}
	}
	s.interruptedVIDs[vid] = true
	return nil
}

// ---- 构造 ----

var kongFPMT0 = time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)

func kongFPMAccount(id int64, schedulable bool) *Account {
	return &Account{ID: id, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: schedulable,
		Credentials: map[string]any{"access_token": "tok", "plan_type": "pro"}, Extra: map[string]any{}}
}

// kongFPMWeekUsage 是只有 7d 窗口的额度响应。
func kongFPMWeekUsage(at time.Time, used float64, resetAfter time.Duration) *OpenAIQuotaUsage {
	return &OpenAIQuotaUsage{PlanType: "pro", FetchedAt: at.Unix(), RateLimit: &OpenAIRateLimit{PrimaryWindow: &OpenAIRateLimitWindow{
		UsedPercent: used, LimitWindowSeconds: 7 * 24 * 3600, ResetAfterSeconds: int64(resetAfter / time.Second)}}}
}

func kongFPMNormal(model string) KongFingerprintRunSummary {
	return KongFingerprintRunSummary{
		Result:             &KongFingerprintTestResult{Execution: KongFingerprintExecCompleted, Verdict: KongFingerprintVerdictMatch, EndReason: "fingerprint_confident", Decided: model},
		FingerprintDecided: model,
		Parts:              []KongFingerprintRunPart{{ReportedModel: model, Valid: true, Novelty: kongFPMPtr(0.01)}},
	}
}

func kongFPMNovel(model string) KongFingerprintRunSummary {
	s := kongFPMNormal(model)
	s.Parts[0].Novelty = kongFPMPtr(0.2)
	return s
}

func kongFPMLuna(model string) KongFingerprintRunSummary {
	return KongFingerprintRunSummary{
		Result:             &KongFingerprintTestResult{Execution: KongFingerprintExecCompleted, Verdict: KongFingerprintVerdictMismatch, EndReason: "fingerprint_confident", Decided: "gpt-6-luna"},
		FingerprintDecided: "gpt-6-luna",
		Parts:              []KongFingerprintRunPart{{ReportedModel: model, Valid: true, Novelty: kongFPMPtr(0.02)}},
	}
}

func kongFPMPtr(v float64) *float64 { return &v }

type kongFPMHarness struct {
	t        *testing.T
	clock    *kongFPMFakeClock
	accounts *kongFPMFakeAccounts
	quota    *kongFPMFakeQuota
	tester   *kongFPMFakeTester
	store    *kongFPMFakeStore
	m        *KongFingerprintMonitor
	answer   map[kongFPMKey]func() KongFingerprintRunSummary
}

func newKongFPMHarness(t *testing.T, accounts ...*Account) *kongFPMHarness {
	h := &kongFPMHarness{t: t, clock: &kongFPMFakeClock{t: kongFPMT0}, accounts: &kongFPMFakeAccounts{byID: map[int64]*Account{}},
		store: &kongFPMFakeStore{}, answer: map[kongFPMKey]func() KongFingerprintRunSummary{}}
	for _, a := range accounts {
		h.accounts.byID[a.ID] = a
	}
	h.quota = &kongFPMFakeQuota{usage: func(*Account) (*OpenAIQuotaUsage, error) {
		return kongFPMWeekUsage(h.clock.now(), 10, 5*24*time.Hour), nil
	}}
	banks := kongFPTestBanks(t)
	h.tester = &kongFPMFakeTester{bank: banks.Current(), clock: h.clock, accounts: h.accounts, busy: map[int64]bool{}, next: func(id int64, model string) KongFingerprintRunSummary {
		if f := h.answer[kongFPMKey{id, model}]; f != nil {
			return f()
		}
		return kongFPMNormal(model)
	}}
	cfg := KongFingerprintMonitorConfig{Enabled: true, Models: []string{"gpt-6.2-sol", "gpt-6.2-astra"}, Interval: 6 * time.Hour, Novelty: 0.10}
	h.m = newKongFingerprintMonitor(cfg, banks, h.tester, h.accounts, h.quota, h.store)
	h.m.now, h.m.jitter = h.clock.now, func() float64 { return 0.5 }
	seq := 0
	h.m.newID = func() string { seq++; return "id-" + time.Duration(seq).String() }
	return h
}

// start 读回（空）状态并纳入范围内的账号。
func (h *kongFPMHarness) start() {
	require.True(h.t, h.m.recover())
	h.m.refreshScope(h.clock.now())
}

// step 推进到 at，跑一轮维护并执行所有已到期的项。
func (h *kongFPMHarness) step(at time.Time) {
	h.clock.t = at
	for i := 0; i < 100; i++ {
		h.m.mu.Lock()
		h.m.maintainLocked(h.clock.now())
		h.m.reconcileOpenEpisodesLocked(h.m.ctx, h.clock.now())
		h.m.flushLocked()
		due, _ := h.m.nextLocked(h.clock.now())
		h.m.mu.Unlock()
		if due == nil {
			return
		}
		h.m.attempt(*due)
	}
	h.t.Fatal("到期项没有收敛")
}

func (h *kongFPMHarness) pair(id int64, model string) *KongFPMPair {
	return h.m.pairs[kongFPMKey{id, model}]
}

// restart 模拟重启：按写进库的各行最新状态建一个新实例并读回。
func (h *kongFPMHarness) restart() {
	pairs, slots, eps, reads := map[kongFPMKey]KongFPMPair{}, map[string]KongFPMSlot{}, map[string]KongFPMEpisode{}, map[int64]KongFPMRead{}
	for _, b := range h.store.batches {
		for _, p := range b.Pairs {
			pairs[kongFPMKey{p.AccountID, p.Model}] = p
		}
		for _, s := range b.Slots {
			slots[s.ID] = s
		}
		for _, e := range b.Episodes {
			eps[e.ID] = e
		}
		for _, r := range b.Reads {
			reads[r.AccountID] = r
		}
	}
	loaded := KongFPMLoaded{}
	for _, p := range pairs {
		loaded.Pairs = append(loaded.Pairs, p)
	}
	for _, s := range slots {
		if s.EndedAt == nil {
			loaded.Slots = append(loaded.Slots, s)
		}
	}
	for _, e := range eps {
		loaded.Episodes = append(loaded.Episodes, e)
	}
	for _, r := range reads {
		loaded.Reads = append(loaded.Reads, r)
	}
	h.store.loaded, h.store.pending = loaded, nil
	old := h.m
	h.m = newKongFingerprintMonitor(old.cfg, old.banks, h.tester, h.accounts, h.quota, h.store)
	h.m.now, h.m.jitter, h.m.newID = old.now, old.jitter, old.newID
	require.True(h.t, h.m.recover())
}

// flush 把待写的写进库，要求写成。
func (h *kongFPMHarness) flush() {
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	require.True(h.t, h.m.flushLocked())
}

// fanoutRuns 是到目前为止执行过的扩散检查次数。
func (h *kongFPMHarness) fanoutRuns() int {
	n := 0
	for _, r := range h.tester.runs {
		if kinds, _ := r.context["slots"].([]string); len(kinds) == 1 && kinds[0] == "fanout" {
			n++
		}
	}
	return n
}

// endedSlots 是写进库的已结束时隙（按 ID 取最新的一版）。
func (h *kongFPMHarness) endedSlots() map[string]KongFPMSlot {
	out := map[string]KongFPMSlot{}
	for _, b := range h.store.batches {
		for _, s := range b.Slots {
			if s.EndedAt != nil {
				out[s.ID] = s
			}
		}
	}
	return out
}

// skip 是这一对当前平时时隙最近一次被跳过的原因。
func (h *kongFPMHarness) skip(id int64, model string) string {
	if s := h.m.slots[h.pair(id, model).SlotID]; s != nil {
		return s.LastSkip
	}
	return ""
}

func (h *kongFPMHarness) episode(id int64, model string) *KongFPMEpisode {
	p := h.pair(id, model)
	if p == nil {
		return nil
	}
	return h.m.episodes[p.EpisodeID]
}

// ---- 归类 ----

func TestKongFPMClassify(t *testing.T) {
	bank := kongFPTestBank(t)
	target := "gpt-6.2-sol"
	completed := func(verdict, decided string, parts ...KongFingerprintRunPart) KongFPMTestFacts {
		return KongFPMTestFacts{Target: target, Execution: KongFingerprintExecCompleted, Verdict: verdict,
			FingerprintDecided: decided, Parts: parts, Threshold: 0.10}
	}
	valid := func(novelty float64) KongFingerprintRunPart {
		return KongFingerprintRunPart{Valid: true, Novelty: &novelty}
	}
	cases := []struct {
		name     string
		facts    KongFPMTestFacts
		category string
		switched string
	}{
		{"一致", completed(KongFingerprintVerdictMatch, target, valid(0.01)), KongFPMCategoryNormal, ""},
		{"回报 luna 快照名", completed(KongFingerprintVerdictMismatch, "", KongFingerprintRunPart{ReportedModel: "GPT-6-luna-2026-11-01"}),
			KongFPMCategoryDowngrade, ""},
		{"回报库里另一个模型", completed(KongFingerprintVerdictMismatch, "", KongFingerprintRunPart{ReportedModel: "gpt-6.2-astra"}),
			KongFPMCategorySuspectSwitch, "gpt-6.2-astra"},
		{"回报库外的名字", completed(KongFingerprintVerdictMismatch, "", KongFingerprintRunPart{ReportedModel: "gpt-7-sol"}),
			KongFPMCategorySuspectNew, ""},
		{"超时前已回报 luna", KongFPMTestFacts{Target: target, Execution: KongFingerprintExecFailed, EndReason: "timeout",
			Parts: []KongFingerprintRunPart{{ReportedModel: "gpt-5.6-luna"}}, Threshold: 0.10}, KongFPMCategoryDowngrade, ""},
		{"执行失败", KongFPMTestFacts{Target: target, Execution: KongFingerprintExecFailed, Threshold: 0.10}, KongFPMCategoryUnmeasured, ""},
		{"没有有效份", completed(KongFingerprintVerdictInconclusive, "", KongFingerprintRunPart{}), KongFPMCategoryUnmeasured, ""},
		{"指纹 luna 且写法陌生", completed(KongFingerprintVerdictMismatch, "gpt-6-luna", valid(0.3)), KongFPMCategoryDowngrade, ""},
		{"写法陌生但闭集一致", completed(KongFingerprintVerdictMatch, target, valid(0.15), valid(0.12)), KongFPMCategorySuspectNew, ""},
		{"指向另一个模型", completed(KongFingerprintVerdictMismatch, "gpt-6.2-astra", valid(0.01)), KongFPMCategorySuspectSwitch, "gpt-6.2-astra"},
		{"落在近亲一对", completed(KongFingerprintVerdictMismatch, "gpt-6-astra", valid(0.01)), KongFPMCategorySuspectSwitch,
			bank.Group[0] + "|" + bank.Group[1]},
		{"判不准", completed(KongFingerprintVerdictInconclusive, "", valid(0.02), valid(0.03)), KongFPMCategorySuspectUnsure, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ev := kongFPMClassify(bank, c.facts)
			require.Equal(t, c.category, ev.Category)
			require.Equal(t, c.switched, ev.SwitchedTo)
		})
	}
	// 与目标相符的回报名也留在依据里（与"没回报"区分）。
	matched := completed(KongFingerprintVerdictMismatch, "gpt-6-luna", KongFingerprintRunPart{ReportedModel: "gpt-6.2-sol-2026-11-20", Valid: true,
		Novelty: kongFPMPtr(0.02)})
	require.Equal(t, "gpt-6.2-sol-2026-11-20", kongFPMClassify(bank, matched).ReportedModel)
	// 测试器因回报名对不上收尾、那一份的记录却没写成：不能算正常。
	lost := completed(KongFingerprintVerdictMismatch, "", valid(0.01))
	lost.EndReason = kongFingerprintEndReportedMismatch
	require.Equal(t, KongFPMCategorySuspectUnsure, kongFPMClassify(bank, lost).Category)
	// 命中的全部信号都记下：luna 归类时 novelty 超线也在依据里。
	ev := kongFPMClassify(bank, completed(KongFingerprintVerdictMismatch, "gpt-6-luna", valid(0.3)))
	require.Contains(t, ev.Signals, "luna")
	require.Contains(t, ev.Signals, "novelty")

	// 多个未发布类之间难分导致判不准：各有效份都落在未发布类内且未发布类总概率达阈值时，归为疑似新模型。
	unrelPart := func(attr string, novelty float64, s1201, s1217, s62 float64) KongFingerprintRunPart {
		scores := make(map[string]float64, len(bank.Models)+2)
		for _, m := range bank.Models {
			scores[m] = s62
		}
		scores["sol-1201"], scores["sol-1217"], scores["gpt-6.2-sol"] = s1201, s1217, s62
		return KongFingerprintRunPart{Valid: true, Novelty: &novelty, Attribution: attr, Scores: scores}
	}
	unrel := func(parts ...KongFingerprintRunPart) KongFPMTestFacts {
		f := completed(KongFingerprintVerdictInconclusive, "", parts...)
		f.Unreleased = []string{"sol-1201", "sol-1217"}
		f.LibraryDigest = bank.Digest()
		f.Beta1, f.Tau = bank.beta1, bank.tau
		return f
	}
	// 两份偏 sol-1217、一份偏 sol-1201、夹杂一份无效份，与目标模型分差悬殊 → 疑似新模型，信号带两个未发布类。
	ev = kongFPMClassify(bank, unrel(
		unrelPart("sol-1217", 0.01, -95, -94, -130),
		KongFingerprintRunPart{Valid: false},
		unrelPart("sol-1201", 0.01, -93, -94, -130),
		unrelPart("sol-1217", 0.02, -96, -95, -131),
	))
	require.Equal(t, KongFPMCategorySuspectNew, ev.Category)
	require.Contains(t, ev.Signals, "fingerprint:sol-1201|sol-1217")
	require.Empty(t, ev.FingerprintDecided)

	// 有效份中有一份偏向已知模型 → 仍归为判不准。
	ev = kongFPMClassify(bank, unrel(
		unrelPart("sol-1217", 0.01, -95, -94, -130),
		unrelPart("gpt-6.2-sol", 0.01, -95, -94, -93),
	))
	require.Equal(t, KongFPMCategorySuspectUnsure, ev.Category)
	require.NotContains(t, ev.Signals, "fingerprint:sol-1201|sol-1217")

	// 各有效份虽都略偏向未发布类，但累计总概率未达阈值 → 仍归为判不准。
	ev = kongFPMClassify(bank, unrel(
		unrelPart("sol-1217", 0.01, -95.0, -94.9, -95.2),
		unrelPart("sol-1201", 0.01, -94.9, -95.0, -95.2),
	))
	require.Equal(t, KongFPMCategorySuspectUnsure, ev.Category)

	// 缺少得分时不做外推 → 仍归为判不准。
	ev = kongFPMClassify(bank, unrel(
		KongFingerprintRunPart{Valid: true, Novelty: kongFPMPtr(0.01), Attribution: "sol-1217"},
		KongFingerprintRunPart{Valid: true, Novelty: kongFPMPtr(0.01), Attribution: "sol-1201"},
	))
	require.Equal(t, KongFPMCategorySuspectUnsure, ev.Category)

	// 得分表仅含未发布类或同库缺模型键 → 仍归为判不准。
	onlyUnrel := KongFingerprintRunPart{
		Valid: true, Novelty: kongFPMPtr(0.01), Attribution: "sol-1217",
		Scores: map[string]float64{"sol-1201": -95, "sol-1217": -94},
	}
	require.Equal(t, KongFPMCategorySuspectUnsure, kongFPMClassify(bank, unrel(onlyUnrel)).Category)
	partial := KongFingerprintRunPart{
		Valid: true, Novelty: kongFPMPtr(0.01), Attribution: "sol-1217",
		Scores: map[string]float64{"sol-1201": -95, "sol-1217": -94, "gpt-6.2-sol": -130},
	}
	require.Equal(t, KongFPMCategorySuspectUnsure, kongFPMClassify(bank, unrel(partial)).Category)

	// 跨库补归类：使用开测记录的 beta1/tau（即使与现行库不同）；若跨库且旧记录无参数则保守归为判不准。
	crossPart := func(attr string) KongFingerprintRunPart {
		scores := map[string]float64{"sol-1201": -200, "sol-1217": -200, "gpt-6.2-sol": -202}
		for i := 0; i < 10; i++ {
			scores[fmt.Sprintf("m%d", i)] = -202
		}
		return KongFingerprintRunPart{Valid: true, Novelty: kongFPMPtr(0.01), Attribution: attr, Scores: scores}
	}
	crossLow := unrel(crossPart("sol-1217"), crossPart("sol-1201"))
	crossLow.LibraryDigest, crossLow.Beta1, crossLow.Tau = "other-digest", 1.0, 0.95
	// beta1=1.0 时累计 -400 vs 11 个 -404：合并概率 2/(2+11*e^-4) ≈ 0.908 < 0.95 → 判不准。
	require.Equal(t, KongFPMCategorySuspectUnsure, kongFPMClassify(bank, crossLow).Category)
	crossHigh := crossLow
	crossHigh.Beta1 = 2.0
	// beta1=2.0 时合并概率 2/(2+11*e^-8) ≈ 0.998 >= 0.95 → 疑似新模型。
	ev = kongFPMClassify(bank, crossHigh)
	require.Equal(t, KongFPMCategorySuspectNew, ev.Category)
	require.Contains(t, ev.Signals, "fingerprint:sol-1201|sol-1217")
	crossMissingParams := crossHigh
	crossMissingParams.Beta1, crossMissingParams.Tau = 0, 0
	require.Equal(t, KongFPMCategorySuspectUnsure, kongFPMClassify(bank, crossMissingParams).Category)

	// novelty 同时超线时两个信号一并记入依据。
	ev = kongFPMClassify(bank, unrel(
		unrelPart("sol-1217", 0.15, -95, -94, -130),
		unrelPart("sol-1201", 0.14, -93, -94, -130),
	))
	require.Equal(t, KongFPMCategorySuspectNew, ev.Category)
	require.Contains(t, ev.Signals, "novelty")
	require.Contains(t, ev.Signals, "fingerprint:sol-1201|sol-1217")
}

// ---- 测前准入 ----

func TestKongFPMAdmit(t *testing.T) {
	now := kongFPMT0
	snap := func(u *OpenAIQuotaUsage) KongFPMSnapshot { return kongFPMSnapshotFrom(map[string]any{}, u, now) }
	two := func(weekUsed, shortUsed float64) *OpenAIQuotaUsage {
		return &OpenAIQuotaUsage{PlanType: "plus", FetchedAt: now.Unix(), RateLimit: &OpenAIRateLimit{
			PrimaryWindow:   &OpenAIRateLimitWindow{UsedPercent: shortUsed, LimitWindowSeconds: 5 * 3600, ResetAfterSeconds: 3600},
			SecondaryWindow: &OpenAIRateLimitWindow{UsedPercent: weekUsed, LimitWindowSeconds: 7 * 24 * 3600, ResetAfterSeconds: 86400}}}
	}
	inactive := &OpenAIQuotaUsage{PlanType: "pro", RateLimit: &OpenAIRateLimit{PrimaryWindow: &OpenAIRateLimitWindow{}}}
	sched, held := kongFPMAccount(1, true), kongFPMAccount(2, false)
	sched.Extra[kongCodexWindowShapeKey], held.Extra[kongCodexWindowShapeKey] = kongCodexShape7d, kongCodexShape7d
	free := kongFPMAccount(3, true)
	free.Credentials["plan_type"] = "free"

	require.Equal(t, "", kongFPMAdmit(sched, snap(kongFPMWeekUsage(now, 50, 5*24*time.Hour)), now))
	require.Equal(t, KongFPMSkipQuotaExhausted, kongFPMAdmit(sched, snap(kongFPMWeekUsage(now, 99, 5*24*time.Hour)), now))
	require.Equal(t, KongFPMSkipNearReset, kongFPMAdmit(sched, snap(kongFPMWeekUsage(now, 50, 10*time.Minute)), now))
	require.Equal(t, "", kongFPMAdmit(held, snap(kongFPMWeekUsage(now, 50, 10*time.Minute)), now), "不可调度的账号临近重置照测")
	require.Equal(t, KongFPMSkipFreePlan, kongFPMAdmit(free, snap(kongFPMWeekUsage(now, 1, time.Hour*24)), now))
	freeResp := kongFPMWeekUsage(now, 1, 24*time.Hour)
	freeResp.PlanType = "free"
	require.Equal(t, KongFPMSkipFreePlan, kongFPMAdmit(sched, snap(freeResp), now), "响应报 free 也跳过")
	require.Equal(t, KongFPMSkipQuotaUnknown, kongFPMAdmit(sched, KongFPMSnapshot{}, now))
	require.Equal(t, "", kongFPMAdmit(sched, snap(two(20, 30)), now))
	shortReset := two(20, 30)
	shortReset.RateLimit.PrimaryWindow.ResetAfterSeconds = 0
	shortSnap := kongFPMSnapshotFrom(map[string]any{}, shortReset, now.Add(-time.Minute))
	require.Equal(t, KongFPMSkipWindowNotStarted, kongFPMAdmit(sched, shortSnap, now), "可调度账号的 5 小时窗口已重置、未开始")
	require.Equal(t, "", kongFPMAdmit(held, shortSnap, now), "不可调度的照测")
	require.Equal(t, KongFPMSkipQuotaExhausted, kongFPMAdmit(sched, snap(two(20, 99.5)), now), "plus 的 5 小时用满")
	// 周窗口未开始：可调度的账号不替它开窗，不可调度的照测。
	inactiveSched := kongFPMSnapshotFrom(sched.Extra, inactive, now)
	require.Equal(t, KongFPMSkipWindowNotStarted, kongFPMAdmit(sched, inactiveSched, now))
	require.Equal(t, "", kongFPMAdmit(held, kongFPMSnapshotFrom(held.Extra, inactive, now), now))
}

func TestKongFPMConfigModels(t *testing.T) {
	models, err := kongFPMParseModels("gpt-6.2-sol, gpt-6.2-astra")
	require.NoError(t, err)
	require.Equal(t, []string{"gpt-6.2-sol", "gpt-6.2-astra"}, models)
	_, err = kongFPMParseModels("gpt-6.1-sol,gpt-6.2-sol")
	require.Error(t, err, "同一条线两个版本")
	_, err = kongFPMParseModels("gpt-6-luna")
	require.Error(t, err, "luna 不能作目标")
	_, err = kongFPMParseModels("gpt-6.1-terra")
	require.Error(t, err, "terra 不能作目标")
}

// ---- 排程与状态 ----

func TestKongFPMBaseSlots(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, true))
	h.start()
	p := h.pair(1, "gpt-6.2-sol")
	require.NotNil(t, p)
	first := h.m.slots[p.SlotID]
	require.Equal(t, kongFPMT0.Add(3*time.Hour), first.PlannedAt, "首个时隙在一个间隔内随机")

	h.step(kongFPMT0.Add(3 * time.Hour))
	require.Len(t, h.tester.runs, 2, "两个目标模型各测一次")
	require.Equal(t, 1, h.quota.calls[1], "同一账号两个模型共用一次额度读取")
	require.Equal(t, []string{"base"}, h.tester.runs[0].context["slots"])
	p = h.pair(1, "gpt-6.2-sol")
	next := h.m.slots[p.SlotID]
	require.Equal(t, kongFPMT0.Add(9*time.Hour), next.PlannedAt, "下一个时隙 = 开始时刻 + T（抖动取中间值）")
	ended := h.store.batches[len(h.store.batches)-1]
	var outcomes []string
	for _, b := range h.store.batches {
		for _, s := range b.Slots {
			if s.ID == first.ID && s.Outcome != "" {
				outcomes = append(outcomes, s.Outcome)
			}
		}
	}
	require.Contains(t, outcomes, "tested")
	require.NotEmpty(t, ended.Classifications)
}

func TestKongFPMSkipAndExpire(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, true))
	h.quota.usage = func(*Account) (*OpenAIQuotaUsage, error) {
		return kongFPMWeekUsage(h.clock.now(), 99.5, 3*24*time.Hour), nil
	}
	h.start()
	slotID := h.pair(1, "gpt-6.2-sol").SlotID
	h.step(kongFPMT0.Add(3 * time.Hour))
	require.Empty(t, h.tester.runs)
	s := h.m.slots[slotID]
	require.Equal(t, KongFPMSkipQuotaExhausted, s.LastSkip)
	require.Equal(t, kongFPMT0.Add(4*time.Hour), s.DueAt, "跳过后 1 小时再看")
	require.Equal(t, KongFPMSkipQuotaExhausted, h.m.Status().Accounts[0].Models[1].SkipReason)
	require.Equal(t, kongFPMT0.Add(3*time.Hour), *h.pair(1, "gpt-6.2-sol").LastAttemptAt, "跳过也记尝试时刻")
	// 读数在 1 小时内只读一次。
	require.Equal(t, 1, h.quota.calls[1])
	// 到原定时刻 + T 还没测成：以"跳过"结束，下一个时隙顺延 T。
	h.step(kongFPMT0.Add(9 * time.Hour))
	require.Nil(t, h.m.slots[slotID])
	require.Equal(t, kongFPMT0.Add(9*time.Hour), h.m.slots[h.pair(1, "gpt-6.2-sol").SlotID].PlannedAt)
}

func TestKongFPMBusyPostpones(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, true))
	h.start()
	h.tester.busy[1] = true
	h.step(kongFPMT0.Add(3 * time.Hour))
	s := h.m.slots[h.pair(1, "gpt-6.2-sol").SlotID]
	require.Equal(t, KongFPMSkipBusy, s.LastSkip)
	require.Equal(t, kongFPMT0.Add(3*time.Hour+10*time.Minute), s.DueAt)
	h.tester.busy[1] = false
	h.tester.onExecute = func(r *kongFPMFakeRun) {
		for _, ms := range h.m.Status().Accounts[0].Models {
			if ms.Model == r.model {
				require.Empty(t, ms.SkipReason, "已经开测的时隙不算正在被跳过")
			}
		}
	}
	h.step(kongFPMT0.Add(3*time.Hour + 10*time.Minute))
	require.Len(t, h.tester.runs, 2)
}

func TestKongFPMEpisodeLifecycle(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, true), kongFPMAccount(2, true))
	key := kongFPMKey{1, "gpt-6.2-sol"}
	novel := true
	h.answer[key] = func() KongFingerprintRunSummary {
		if novel {
			return kongFPMNovel("gpt-6.2-sol")
		}
		return kongFPMNormal("gpt-6.2-sol")
	}
	h.start()
	h.step(kongFPMT0.Add(3 * time.Hour))

	e := h.episode(1, "gpt-6.2-sol")
	require.NotNil(t, e, "异常开段")
	require.Nil(t, e.Shown, "一次异常只在复查中")
	p := h.pair(1, "gpt-6.2-sol")
	require.True(t, p.Tracking)
	require.Equal(t, kongFPMT0.Add(3*time.Hour+30*time.Minute), *p.TrackDue)
	// 扩散检查：另一个账号的同一模型都已在这一轮测过（平时时隙同时到期），待检标记随之清掉。
	require.False(t, h.pair(2, "gpt-6.2-sol").FanoutPending)
	require.NotNil(t, p.FanoutOpenedAt)

	h.step(kongFPMT0.Add(3*time.Hour + 30*time.Minute))
	e = h.episode(1, "gpt-6.2-sol")
	require.NotNil(t, e.Shown, "两次同类异常就显示")
	require.Equal(t, KongFPMCategorySuspectNew, e.Shown.Category)
	require.Equal(t, 2, e.Anomalies)

	novel = false
	h.step(kongFPMT0.Add(4 * time.Hour))
	require.NotNil(t, h.episode(1, "gpt-6.2-sol"), "一次正常不结束")
	h.step(kongFPMT0.Add(4*time.Hour + 30*time.Minute))
	require.Nil(t, h.episode(1, "gpt-6.2-sol"), "连续两次正常结束")
	ended := h.m.episodes[e.ID]
	require.Equal(t, "recovered", ended.EndReason)
	require.False(t, h.pair(1, "gpt-6.2-sol").Tracking)

	st := h.m.Status()
	var kinds []string
	for _, ev := range st.Recent {
		kinds = append(kinds, ev.Kind)
	}
	require.ElementsMatch(t, []string{"shown", "ended"}, kinds)
}

func TestKongFPMFanout(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, true), kongFPMAccount(2, true))
	h.start()
	// 让账号 2 的平时时隙晚很多，单看扩散检查。
	p2 := h.pair(2, "gpt-6.2-sol")
	h.m.slots[p2.SlotID].DueAt = kongFPMT0.Add(5 * time.Hour)
	h.m.slots[h.pair(2, "gpt-6.2-astra").SlotID].DueAt = kongFPMT0.Add(5 * time.Hour)
	h.answer[kongFPMKey{1, "gpt-6.2-sol"}] = func() KongFingerprintRunSummary { return kongFPMLuna("gpt-6.2-sol") }
	h.step(kongFPMT0.Add(3 * time.Hour))

	e := h.episode(1, "gpt-6.2-sol")
	require.NotNil(t, e.Shown, "降智一次就显示")
	require.Equal(t, KongFPMCategoryDowngrade, e.Shown.Category)
	var fanout *kongFPMFakeRun
	for _, r := range h.tester.runs {
		if kinds, _ := r.context["slots"].([]string); len(kinds) == 1 && kinds[0] == "fanout" {
			fanout = r
		}
	}
	require.NotNil(t, fanout, "其他账号的同一模型立即补测一次")
	require.False(t, h.pair(2, "gpt-6.2-sol").FanoutPending, "扩散检查执行过一次就清掉")
	require.Nil(t, h.pair(2, "gpt-6.2-sol").TrackDue)
	require.False(t, h.pair(2, "gpt-6.2-astra").FanoutPending, "只扩散这个模型")
}

func TestKongFPMShownReplaced(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	seq := []func(string) KongFingerprintRunSummary{kongFPMLuna, kongFPMNovel, kongFPMNovel}
	i := 0
	h.answer[kongFPMKey{1, "gpt-6.2-sol"}] = func() KongFingerprintRunSummary {
		f := seq[min(i, len(seq)-1)]
		i++
		return f("gpt-6.2-sol")
	}
	h.start()
	h.step(kongFPMT0.Add(3 * time.Hour))
	h.step(kongFPMT0.Add(3*time.Hour + 30*time.Minute))
	e := h.episode(1, "gpt-6.2-sol")
	require.Equal(t, KongFPMCategoryDowngrade, e.Shown.Category, "第二次疑似新模型只有一次，仍显示降智")
	h.step(kongFPMT0.Add(4 * time.Hour))
	e = h.episode(1, "gpt-6.2-sol")
	require.Equal(t, KongFPMCategorySuspectNew, e.Shown.Category, "连续两次同类异常替换先前的结论")
	require.Len(t, e.History, 1)
	require.Equal(t, KongFPMCategoryDowngrade, e.History[0].Category)
	require.NotNil(t, e.History[0].Until)
}

func TestKongFPMTrackingStopsAndUnverified(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	novel := true
	h.answer[kongFPMKey{1, "gpt-6.2-sol"}] = func() KongFingerprintRunSummary {
		if novel {
			return kongFPMNovel("gpt-6.2-sol")
		}
		return KongFingerprintRunSummary{Result: &KongFingerprintTestResult{Execution: KongFingerprintExecFailed, EndReason: "upstream_status"},
			Parts: []KongFingerprintRunPart{{}}}
	}
	h.start()
	h.step(kongFPMT0.Add(3 * time.Hour))
	novel = false // 之后一直测不出
	for at := kongFPMT0.Add(3*time.Hour + 30*time.Minute); at.Before(kongFPMT0.Add(16 * time.Hour)); at = at.Add(30 * time.Minute) {
		h.step(at)
	}
	p := h.pair(1, "gpt-6.2-sol")
	require.False(t, p.Tracking, "12 小时没有有效结果就停止追踪")
	require.NotNil(t, h.episode(1, "gpt-6.2-sol"), "段还在")
	h.step(kongFPMT0.Add(27*time.Hour + time.Minute))
	require.Nil(t, h.episode(1, "gpt-6.2-sol"), "从没显示过的段 24 小时取不到有效结果就结束")
}

func TestKongFPMRemoveStopsEpisode(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	h.answer[kongFPMKey{1, "gpt-6.2-sol"}] = func() KongFingerprintRunSummary { return kongFPMLuna("gpt-6.2-sol") }
	h.start()
	h.step(kongFPMT0.Add(3 * time.Hour))
	e := h.episode(1, "gpt-6.2-sol")
	require.NotNil(t, e)
	delete(h.accounts.byID, 1)
	h.m.refreshScope(h.clock.now())
	require.Nil(t, h.pair(1, "gpt-6.2-sol"))
	require.Equal(t, "stopped", h.m.episodes[e.ID].EndReason)
}

func TestKongFPMRecover(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	p := KongFPMPair{AccountID: 1, Model: "gpt-6.2-sol", IncludedAt: kongFPMT0, SlotID: "slot-a"}
	q := KongFPMPair{AccountID: 1, Model: "gpt-6.2-astra", IncludedAt: kongFPMT0, SlotID: "slot-b"}
	h.store.loaded = KongFPMLoaded{
		Pairs: []KongFPMPair{p, q},
		Slots: []KongFPMSlot{
			{ID: "slot-a", AccountID: 1, Model: "gpt-6.2-sol", PlannedAt: kongFPMT0, DueAt: kongFPMT0, VerificationID: "t-done"},
			{ID: "slot-b", AccountID: 1, Model: "gpt-6.2-astra", PlannedAt: kongFPMT0, DueAt: kongFPMT0, VerificationID: "t-cut"},
		},
	}
	h.store.pending = []KongFPMStoredTest{{AccountID: 1, Kinds: []string{"base"}, Facts: KongFPMTestFacts{
		TestID: "t-done", StartedAt: kongFPMT0, Target: "gpt-6.2-sol", Execution: KongFingerprintExecCompleted,
		Verdict: KongFingerprintVerdictMismatch, FingerprintDecided: "gpt-6-luna", Threshold: 0.10,
		Parts: []KongFingerprintRunPart{{Valid: true, Novelty: kongFPMPtr(0.02)}}}}}
	h.clock.advance(time.Hour)
	require.True(t, h.m.recover())
	sol := h.pair(1, "gpt-6.2-sol")
	require.NotEqual(t, "slot-a", sol.SlotID, "补归类关掉绑定它的时隙")
	require.Equal(t, KongFPMCategoryDowngrade, h.episode(1, "gpt-6.2-sol").Shown.Category)
	astra := h.pair(1, "gpt-6.2-astra")
	require.NotEqual(t, "slot-b", astra.SlotID, "没测完的时隙按中断结束")
	var interrupted bool
	for _, b := range h.store.batches {
		for _, s := range b.Slots {
			if s.ID == "slot-b" && s.Outcome == "interrupted" {
				interrupted = true
			}
		}
		if _, ok := b.Classifications["t-done"]; ok {
			require.Equal(t, KongFPMCategoryDowngrade, b.Classifications["t-done"].Category)
		}
	}
	require.True(t, interrupted)
	require.Empty(t, h.tester.runs, "重启不重新测")
}

func TestKongFPMQuotaReadFailureSkips(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	h.quota.usage = func(*Account) (*OpenAIQuotaUsage, error) { return nil, errors.New("401") }
	h.start()
	h.step(kongFPMT0.Add(3 * time.Hour))
	require.Empty(t, h.tester.runs)
	require.Equal(t, KongFPMSkipQuotaReadFailed, h.skip(1, "gpt-6.2-sol"))
	require.Equal(t, 1, h.quota.calls[1], "读失败也算一次，1 小时内不再读")
}

func TestKongFPMRateLimitedSkipsWithoutRead(t *testing.T) {
	a := kongFPMAccount(1, true)
	until := kongFPMT0.Add(10 * time.Hour)
	a.RateLimitResetAt = &until
	h := newKongFPMHarness(t, a)
	h.start()
	h.step(kongFPMT0.Add(3 * time.Hour))
	require.Empty(t, h.tester.runs)
	require.Zero(t, h.quota.calls[1])
	require.Equal(t, KongFPMSkipRateLimited, h.skip(1, "gpt-6.2-sol"))
}

func TestKongFPMRecoverCancelledIsInterrupted(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	h.store.loaded = KongFPMLoaded{
		Pairs: []KongFPMPair{{AccountID: 1, Model: "gpt-6.2-sol", IncludedAt: kongFPMT0, SlotID: "slot-a"}},
		Slots: []KongFPMSlot{{ID: "slot-a", AccountID: 1, Model: "gpt-6.2-sol", PlannedAt: kongFPMT0, DueAt: kongFPMT0, VerificationID: "t-cut"}},
	}
	// 停机时被取消，取消前已有一份回报了 luna：时隙记为中断，已落库的份照常归类。
	h.store.pending = []KongFPMStoredTest{{AccountID: 1, Kinds: []string{"base"}, Facts: KongFPMTestFacts{
		TestID: "t-cut", StartedAt: kongFPMT0, Target: "gpt-6.2-sol", Execution: KongFingerprintExecCancelled,
		EndReason: "cancelled", Threshold: 0.10, Parts: []KongFingerprintRunPart{{ReportedModel: "gpt-6-luna"}}}}}
	h.clock.advance(time.Hour)
	require.True(t, h.m.recover())
	var outcome string
	for _, b := range h.store.batches {
		for _, s := range b.Slots {
			if s.ID == "slot-a" && s.Outcome != "" {
				outcome = s.Outcome
			}
		}
	}
	require.Equal(t, "interrupted", outcome)
	require.Equal(t, KongFPMCategoryDowngrade, h.episode(1, "gpt-6.2-sol").Shown.Category)
}

func TestKongFPMRecheckAfterBegin(t *testing.T) {
	// 读额度期间账号恢复了调度：取得执行权后按执行要用的账号再判，周窗口未开始就放弃。
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	h.quota.usage = func(a *Account) (*OpenAIQuotaUsage, error) {
		h.accounts.byID[1].Schedulable = true
		return &OpenAIQuotaUsage{PlanType: "pro", FetchedAt: h.clock.now().Unix(), RateLimit: &OpenAIRateLimit{
			PrimaryWindow: &OpenAIRateLimitWindow{LimitWindowSeconds: 7 * 24 * 3600}}}, nil
	}
	h.accounts.byID[1].Extra[kongCodexWindowShapeKey] = kongCodexShape7d
	h.start()
	h.step(kongFPMT0.Add(3 * time.Hour))
	require.Empty(t, h.tester.runs)
	// 第一个模型取得执行权后才发现、放弃；第二个模型开测前读到的账号已可调度，直接跳过。
	require.Equal(t, 1, h.tester.aborted)
	require.Equal(t, KongFPMSkipWindowNotStarted, h.skip(1, "gpt-6.2-sol"))
	require.Equal(t, KongFPMSkipWindowNotStarted, h.skip(1, "gpt-6.2-astra"))
}

func TestKongFPMBindPersistedBeforeExecute(t *testing.T) {
	// 开测前就把时隙绑定、开测时刻与执行掉的扩散检查写进库：测到一半退出也不会重发。
	h := newKongFPMHarness(t, kongFPMAccount(1, true), kongFPMAccount(2, true))
	h.start()
	for _, model := range []string{"gpt-6.2-sol", "gpt-6.2-astra"} {
		h.m.slots[h.pair(2, model).SlotID].DueAt = kongFPMT0.Add(5 * time.Hour)
	}
	h.answer[kongFPMKey{1, "gpt-6.2-sol"}] = func() KongFingerprintRunSummary { return kongFPMLuna("gpt-6.2-sol") }
	checked := false
	h.tester.onExecute = func(r *kongFPMFakeRun) {
		if kinds, _ := r.context["slots"].([]string); len(kinds) != 1 || kinds[0] != "fanout" {
			return
		}
		last := h.store.batches[len(h.store.batches)-1]
		for _, p := range last.Pairs {
			if p.AccountID == 2 && p.Model == "gpt-6.2-sol" {
				require.False(t, p.FanoutPending, "扩散检查在开测时就算执行过")
				require.NotNil(t, p.LastAttemptAt)
				checked = true
			}
		}
	}
	h.step(kongFPMT0.Add(3 * time.Hour))
	require.True(t, checked)
	// 平时时隙绑定时写下开测时刻。
	for _, b := range h.store.batches {
		for _, s := range b.Slots {
			if s.VerificationID != "" && s.Outcome == "" {
				require.NotNil(t, s.StartedAt)
			}
		}
	}
}

func TestKongFPMLongDowntimeSkipsMissedSlots(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	h.start()
	first := h.pair(1, "gpt-6.2-sol").SlotID // 原定 3h
	h.step(kongFPMT0.Add(23 * time.Hour))    // 停了 20 小时
	var ended []KongFPMSlot
	for _, b := range h.store.batches {
		for _, s := range b.Slots {
			if s.Model == "gpt-6.2-sol" && s.Outcome != "" {
				ended = append(ended, s)
			}
		}
	}
	require.Equal(t, first, ended[0].ID)
	require.Equal(t, "skipped", ended[0].Outcome)
	require.Equal(t, kongFPMT0.Add(9*time.Hour), *ended[0].EndedAt, "结束时刻记截止线，停机那段导出为无记录")
	require.Equal(t, "not_attempted", ended[0].LastSkip)
	// 中间过期的时隙不补建，从还没过期的那一个（原定 21h）接着测。
	tested := ended[len(ended)-1]
	require.Equal(t, "tested", tested.Outcome)
	require.Equal(t, kongFPMT0.Add(21*time.Hour), tested.PlannedAt)
	require.Len(t, ended, 2)
}

func TestKongFPMFanoutCooldownSurvivesRemoval(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, false), kongFPMAccount(2, false), kongFPMAccount(3, false))
	h.start()
	for _, id := range []int64{2, 3} {
		for _, model := range []string{"gpt-6.2-sol", "gpt-6.2-astra"} {
			h.m.slots[h.pair(id, model).SlotID].DueAt = kongFPMT0.Add(5 * time.Hour)
		}
	}
	h.answer[kongFPMKey{1, "gpt-6.2-sol"}] = func() KongFingerprintRunSummary { return kongFPMLuna("gpt-6.2-sol") }
	h.answer[kongFPMKey{2, "gpt-6.2-sol"}] = func() KongFingerprintRunSummary { return kongFPMLuna("gpt-6.2-sol") }
	h.step(kongFPMT0.Add(3 * time.Hour)) // 账号 1 开扩散，账号 2 的扩散检查也测出降智
	delete(h.accounts.byID, 1)
	h.m.refreshScope(h.clock.now())
	require.Nil(t, h.pair(1, "gpt-6.2-sol"))
	require.NotNil(t, h.episode(2, "gpt-6.2-sol"))
	require.False(t, h.pair(3, "gpt-6.2-sol").FanoutPending, "触发的账号移出了，冷却照样算")
}

func TestKongFPMRecoverDropsUnconfiguredModel(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	h.store.loaded = KongFPMLoaded{
		Pairs:    []KongFPMPair{{AccountID: 1, Model: "gpt-6.1-sol", IncludedAt: kongFPMT0, SlotID: "slot-old", EpisodeID: "ep-old"}},
		Slots:    []KongFPMSlot{{ID: "slot-old", AccountID: 1, Model: "gpt-6.1-sol", PlannedAt: kongFPMT0, DueAt: kongFPMT0}},
		Episodes: []KongFPMEpisode{{ID: "ep-old", AccountID: 1, Model: "gpt-6.1-sol", StartedAt: kongFPMT0, LastValidAt: kongFPMT0}},
	}
	require.True(t, h.m.recover())
	require.Nil(t, h.pair(1, "gpt-6.1-sol"), "不在配置里的模型重启时就移出，不等账号列表")
	require.Equal(t, "stopped", h.m.episodes["ep-old"].EndReason)
	h.accounts.byID = map[int64]*Account{} // 账号列表即使读不到，也不会再测旧模型
	h.step(kongFPMT0.Add(time.Hour))
	require.Empty(t, h.tester.runs)
}

func TestKongFPMBindWriteFailureDoesNotExecute(t *testing.T) {
	// 开测前的状态写不进库就不开测：放弃执行权、推后 10 分钟，内存里的绑定与扩散消耗都退回。
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	h.start()
	p := h.pair(1, "gpt-6.2-sol")
	since := kongFPMT0
	p.FanoutPending, p.FanoutSince, p.TrackDue = true, &since, &since
	slotID := p.SlotID
	h.store.fail = true
	h.step(kongFPMT0.Add(3 * time.Hour))
	require.Empty(t, h.tester.runs)
	require.Equal(t, 2, h.tester.aborted)
	s := h.m.slots[slotID]
	require.Empty(t, s.VerificationID)
	require.Nil(t, s.StartedAt)
	require.Equal(t, KongFPMSkipStateWriteFailed, s.LastSkip)
	require.Equal(t, kongFPMT0.Add(3*time.Hour+10*time.Minute), s.DueAt)
	require.True(t, h.pair(1, "gpt-6.2-sol").FanoutPending, "扩散检查没执行，保留")
	// 库恢复后照常开测，之前积压的状态随开测一起写进去。
	h.store.fail = false
	h.step(kongFPMT0.Add(3*time.Hour + 10*time.Minute))
	require.Len(t, h.tester.runs, 2)
	require.True(t, h.m.dirty.empty())
}

func TestKongFPMClassificationWrittenWithNextBind(t *testing.T) {
	// 测完后的状态写失败：留在待写里，下一次开测前的写库连同它一起写进去，否则不开测。
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	h.start()
	h.store.failOn = func(b *KongFPMBatch) bool { return len(b.Classifications) > 0 }
	h.step(kongFPMT0.Add(3 * time.Hour))
	require.Len(t, h.tester.runs, 1, "第一个模型测完后写库失败，第二个模型开测前写不成就不开测")
	require.False(t, h.m.dirty.empty())
	h.store.failOn = nil
	h.m.mu.Lock()
	require.True(t, h.m.flushLocked())
	h.m.mu.Unlock()
	last := h.store.batches[len(h.store.batches)-1]
	require.Len(t, last.Classifications, 1)
	for _, p := range last.Pairs {
		require.NotNil(t, p.LastAttemptAt, "写的是最新状态")
	}
}

func TestKongFPMRecoverHistoricTime(t *testing.T) {
	// 补归类按测试的收尾时刻推进：开扩散记当时的时刻，重启时早已作废。
	h := newKongFPMHarness(t, kongFPMAccount(1, false), kongFPMAccount(2, false))
	h.store.loaded = KongFPMLoaded{
		Pairs: []KongFPMPair{{AccountID: 1, Model: "gpt-6.2-sol", IncludedAt: kongFPMT0, SlotID: "slot-a"},
			{AccountID: 2, Model: "gpt-6.2-sol", IncludedAt: kongFPMT0, SlotID: "slot-b"}},
		Slots: []KongFPMSlot{{ID: "slot-a", AccountID: 1, Model: "gpt-6.2-sol", PlannedAt: kongFPMT0, DueAt: kongFPMT0, VerificationID: "t-1"},
			{ID: "slot-b", AccountID: 2, Model: "gpt-6.2-sol", PlannedAt: kongFPMT0.Add(20 * time.Hour), DueAt: kongFPMT0.Add(20 * time.Hour)}},
	}
	finished := kongFPMT0.Add(time.Minute)
	h.store.pending = []KongFPMStoredTest{{AccountID: 1, Kinds: []string{"base"}, FinishedAt: finished,
		Facts: KongFPMTestFacts{TestID: "t-1", StartedAt: kongFPMT0, Target: "gpt-6.2-sol", Execution: KongFingerprintExecCompleted,
			Verdict: KongFingerprintVerdictMismatch, FingerprintDecided: "gpt-6-luna", Threshold: 0.10,
			Parts: []KongFingerprintRunPart{{Valid: true, Novelty: kongFPMPtr(0.02)}}}}}
	h.clock.advance(8 * time.Hour)
	require.True(t, h.m.recover())
	e := h.episode(1, "gpt-6.2-sol")
	require.Equal(t, KongFPMCategoryDowngrade, e.Shown.Category)
	require.Equal(t, finished, *h.pair(1, "gpt-6.2-sol").FanoutOpenedAt)
	h.m.mu.Lock()
	h.m.maintainLocked(h.clock.now())
	h.m.mu.Unlock()
	require.False(t, h.pair(2, "gpt-6.2-sol").FanoutPending, "8 小时前开的扩散检查已作废")
}

func TestKongFPMFanoutCooldownSurvivesReinclusionAndRestart(t *testing.T) {
	h := newKongFPMHarness(t, kongFPMAccount(1, false), kongFPMAccount(2, false), kongFPMAccount(3, false))
	h.start()
	for _, id := range []int64{2, 3} {
		for _, model := range []string{"gpt-6.2-sol", "gpt-6.2-astra"} {
			h.m.slots[h.pair(id, model).SlotID].DueAt = kongFPMT0.Add(5 * time.Hour)
		}
	}
	h.answer[kongFPMKey{1, "gpt-6.2-sol"}] = func() KongFingerprintRunSummary { return kongFPMLuna("gpt-6.2-sol") }
	h.step(kongFPMT0.Add(3 * time.Hour)) // 账号 1 开扩散，2、3 各补测一次
	acc1 := h.accounts.byID[1]
	opened := *h.pair(1, "gpt-6.2-sol").FanoutOpenedAt
	delete(h.accounts.byID, 1)
	h.m.refreshScope(h.clock.now())
	h.flush()
	h.accounts.byID[1] = acc1
	h.m.refreshScope(h.clock.now()) // 重新纳入
	h.flush()
	require.Equal(t, opened, *h.pair(1, "gpt-6.2-sol").FanoutOpenedAt, "重新纳入带回开扩散的时刻")
	fanouts := h.fanoutRuns()
	h.restart()
	require.Equal(t, opened, *h.pair(1, "gpt-6.2-sol").FanoutOpenedAt, "重启后从库里读回")
	h.answer[kongFPMKey{2, "gpt-6.2-sol"}] = func() KongFingerprintRunSummary { return kongFPMLuna("gpt-6.2-sol") }
	h.m.slots[h.pair(2, "gpt-6.2-sol").SlotID].DueAt = kongFPMT0.Add(4 * time.Hour)
	h.step(kongFPMT0.Add(4 * time.Hour))
	require.NotNil(t, h.episode(2, "gpt-6.2-sol"))
	require.Equal(t, fanouts, h.fanoutRuns(), "6 小时冷却在重启后照样算，没有新的扩散检查")
}

func TestKongFPMIdentityChange(t *testing.T) {
	// 读额度时账号被重新授权成别的上游账号：快照不是它的，不开测；之后按新身份重读。
	a := kongFPMAccount(1, false)
	a.Credentials["chatgpt_account_id"] = "acct-A"
	h := newKongFPMHarness(t, a)
	h.quota.usage = func(*Account) (*OpenAIQuotaUsage, error) {
		h.accounts.byID[1].Credentials["chatgpt_account_id"] = "acct-B"
		return kongFPMWeekUsage(h.clock.now(), 10, 5*24*time.Hour), nil
	}
	h.start()
	h.step(kongFPMT0.Add(3 * time.Hour))
	// 先到的模型：快照按旧身份读的，放弃；后到的模型：身份对不上就重读（不等 1 小时），按新身份开测。
	require.Equal(t, 1, h.tester.aborted)
	require.Len(t, h.tester.runs, 1)
	require.Equal(t, 2, h.quota.calls[1])
	skipped := 0
	for _, model := range []string{"gpt-6.2-sol", "gpt-6.2-astra"} {
		if h.skip(1, model) == KongFPMSkipQuotaUnknown {
			skipped++
		}
	}
	require.Equal(t, 1, skipped)
}

func TestKongFPMSlotDeadlineAtBind(t *testing.T) {
	// 选中时还没过截止线，读额度期间过了：不再绑定这个时隙。
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	h.start()
	for _, model := range []string{"gpt-6.2-sol", "gpt-6.2-astra"} {
		h.m.slots[h.pair(1, model).SlotID].DueAt = kongFPMT0.Add(9*time.Hour - time.Minute)
	}
	h.quota.usage = func(*Account) (*OpenAIQuotaUsage, error) {
		h.clock.advance(2 * time.Minute)
		return kongFPMWeekUsage(h.clock.now(), 10, 5*24*time.Hour), nil
	}
	h.clock.t = kongFPMT0.Add(9*time.Hour - time.Minute)
	h.m.mu.Lock()
	due, _ := h.m.nextLocked(h.clock.now())
	h.m.mu.Unlock()
	require.NotNil(t, due)
	slotID := due.slotID // 两个模型同时到期，选中哪个不固定
	h.m.attempt(*due)
	require.Empty(t, h.tester.runs)
	require.Nil(t, h.m.slots[slotID], "开测前按此刻结算，过了截止线的时隙以跳过结束")
	h.flush()
	ended, ok := h.endedSlots()[slotID]
	require.True(t, ok)
	require.Equal(t, "skipped", ended.Outcome)
	require.Empty(t, ended.VerificationID, "没有绑定测试")
}

func TestKongFPMObservationAdvancedAtStart(t *testing.T) {
	// 观察期的测试开测时就把下一次追踪推后写库：测到一半退出、马上重启也不立刻重测。
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	h.answer[kongFPMKey{1, "gpt-6.2-sol"}] = func() KongFingerprintRunSummary { return kongFPMNovel("gpt-6.2-sol") }
	h.start()
	h.step(kongFPMT0.Add(3 * time.Hour)) // 开段，30 分钟后追踪
	checked := false
	h.tester.onExecute = func(r *kongFPMFakeRun) {
		last := h.store.batches[len(h.store.batches)-1]
		for _, p := range last.Pairs {
			if p.AccountID == 1 && p.Model == "gpt-6.2-sol" {
				require.Equal(t, kongFPMT0.Add(4*time.Hour), *p.TrackDue, "开测时已推到下一次")
				checked = true
			}
		}
	}
	h.step(kongFPMT0.Add(3*time.Hour + 30*time.Minute))
	require.True(t, checked)
}

func TestKongFPMRecoverInterruptedAfterLongDowntime(t *testing.T) {
	// 已绑定测试时进程被终止，停了 36 小时才启动：中断的时隙结束时刻不越过它的截止线，后继直接从还没过期的那一格排。
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	started := kongFPMT0
	h.store.loaded = KongFPMLoaded{
		Pairs: []KongFPMPair{{AccountID: 1, Model: "gpt-6.2-sol", IncludedAt: kongFPMT0, SlotID: "slot-a"}},
		Slots: []KongFPMSlot{{ID: "slot-a", AccountID: 1, Model: "gpt-6.2-sol", CreatedAt: kongFPMT0, PlannedAt: kongFPMT0,
			DueAt: kongFPMT0, VerificationID: "t-cut", StartedAt: &started}},
	}
	h.clock.advance(36 * time.Hour)
	require.True(t, h.m.recover())
	h.m.mu.Lock()
	h.m.maintainLocked(h.clock.now())
	h.m.mu.Unlock()
	h.flush()
	ended := h.endedSlots()
	require.Len(t, ended, 1, "停机中间的时隙不补建")
	require.Equal(t, "interrupted", ended["slot-a"].Outcome)
	require.Equal(t, kongFPMT0.Add(6*time.Hour), *ended["slot-a"].EndedAt)
	next := h.m.slots[h.pair(1, "gpt-6.2-sol").SlotID]
	require.Equal(t, kongFPMT0.Add(36*time.Hour), next.PlannedAt)
	for _, s := range ended {
		require.False(t, s.EndedAt.Before(s.CreatedAt), "结束不早于建立")
	}
}

func TestKongFPMRemoveExpiredSlotKeepsDeadline(t *testing.T) {
	// 停机期间从配置里去掉了模型：移出前就已过期的时隙照过期记，不拖到重启（移出）的时刻。
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	h.store.loaded = KongFPMLoaded{
		Pairs: []KongFPMPair{{AccountID: 1, Model: "gpt-6.1-sol", IncludedAt: kongFPMT0, SlotID: "slot-old"}},
		Slots: []KongFPMSlot{{ID: "slot-old", AccountID: 1, Model: "gpt-6.1-sol", CreatedAt: kongFPMT0, PlannedAt: kongFPMT0.Add(3 * time.Hour),
			DueAt: kongFPMT0.Add(3 * time.Hour)}},
	}
	h.clock.advance(20 * time.Hour)
	require.True(t, h.m.recover())
	s := h.endedSlots()["slot-old"]
	require.Equal(t, "skipped", s.Outcome)
	require.Equal(t, "not_attempted", s.LastSkip)
	require.Equal(t, kongFPMT0.Add(9*time.Hour), *s.EndedAt)
	// 账号在停机期间被停用、启动后第一次刷新范围才发现：同样。
	h2 := newKongFPMHarness(t, kongFPMAccount(1, false))
	h2.start()
	slotID := h2.pair(1, "gpt-6.2-sol").SlotID // 原定 3h
	h2.flush()
	h2.restart()
	h2.clock.advance(20 * time.Hour)
	delete(h2.accounts.byID, 1)
	h2.m.refreshScope(h2.clock.now())
	require.Equal(t, "skipped", h2.m.dirty.slots[slotID].Outcome)
	require.Equal(t, kongFPMT0.Add(9*time.Hour), *h2.m.dirty.slots[slotID].EndedAt)
}

func TestKongFPMUnverifiedDeadlineCrossedBeforeStart(t *testing.T) {
	// 只异常过一次、没显示的段，读额度期间跨过了 24 小时：先以"未能复查"结束，新的异常开新段、不显示。
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	h.answer[kongFPMKey{1, "gpt-6.2-sol"}] = func() KongFingerprintRunSummary { return kongFPMNovel("gpt-6.2-sol") }
	h.start()
	h.step(kongFPMT0.Add(3 * time.Hour))
	old := h.episode(1, "gpt-6.2-sol")
	require.NotNil(t, old)
	require.Nil(t, old.Shown)
	p := h.pair(1, "gpt-6.2-sol")
	p.Tracking, p.TrackDue = false, nil // 之后一直没测成，追踪早已停
	deadline := old.LastValidAt.Add(24 * time.Hour)
	s := h.m.slots[p.SlotID]
	s.PlannedAt, s.DueAt = deadline.Add(-time.Hour), deadline.Add(-10*time.Second)
	h.m.slots[h.pair(1, "gpt-6.2-astra").SlotID].DueAt = deadline.Add(10 * time.Hour)
	h.quota.usage = func(*Account) (*OpenAIQuotaUsage, error) {
		h.clock.advance(20 * time.Second)
		return kongFPMWeekUsage(h.clock.now(), 10, 5*24*time.Hour), nil
	}
	h.step(deadline.Add(-10 * time.Second))
	require.Equal(t, "unverified", h.m.episodes[old.ID].EndReason)
	require.Equal(t, deadline, *h.m.episodes[old.ID].EndedAt)
	e := h.episode(1, "gpt-6.2-sol")
	require.NotNil(t, e)
	require.NotEqual(t, old.ID, e.ID)
	require.Equal(t, 1, e.Anomalies)
	require.Nil(t, e.Shown, "两次孤立的异常不合成一次显示")
}

func TestKongFPMCancelledAtShutdownUsesSummary(t *testing.T) {
	// 停机时取消的测试：测试器已收尾，就用内存里的摘要归类（库里可能少一份），时隙记为中断。
	h := newKongFPMHarness(t, kongFPMAccount(1, false))
	h.answer[kongFPMKey{1, "gpt-6.2-sol"}] = func() KongFingerprintRunSummary {
		return KongFingerprintRunSummary{Result: &KongFingerprintTestResult{Execution: KongFingerprintExecCancelled, EndReason: "cancelled"},
			Parts: []KongFingerprintRunPart{{ReportedModel: "gpt-6-luna"}}}
	}
	h.start()
	slotID := h.pair(1, "gpt-6.2-sol").SlotID
	h.tester.onExecute = func(r *kongFPMFakeRun) {
		if r.model == "gpt-6.2-sol" {
			h.m.cancel()
		}
	}
	h.clock.t = kongFPMT0.Add(3 * time.Hour)
	for i := 0; i < 2; i++ {
		h.m.mu.Lock()
		due, _ := h.m.nextLocked(h.clock.now())
		h.m.mu.Unlock()
		if due == nil {
			break
		}
		h.m.attempt(*due)
	}
	require.Equal(t, KongFPMCategoryDowngrade, h.episode(1, "gpt-6.2-sol").Shown.Category)
	require.Equal(t, "interrupted", h.endedSlots()[slotID].Outcome)
}

func TestKongFPMConfigDefaultOn(t *testing.T) {
	t.Setenv("KONG_FINGERPRINT_MONITOR", "")
	cfg, err := KongFingerprintMonitorConfigFromEnv()
	require.NoError(t, err)
	require.True(t, cfg.Enabled, "缺省开启")
	require.Equal(t, []string{"gpt-6.2-sol", "gpt-6.3-astra"}, cfg.Models)
	require.NoError(t, cfg.validate(kongFPTestBank(t)), "缺省目标都能在内置库上测")
	require.Equal(t, 6*time.Hour, cfg.Interval)
	t.Setenv("KONG_FINGERPRINT_MONITOR", "off")
	cfg, err = KongFingerprintMonitorConfigFromEnv()
	require.NoError(t, err)
	require.False(t, cfg.Enabled)
	t.Setenv("KONG_FINGERPRINT_MONITOR", "yes")
	_, err = KongFingerprintMonitorConfigFromEnv()
	require.Error(t, err)
}
