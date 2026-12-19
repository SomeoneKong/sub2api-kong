package service

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// 指纹巡测（fork 专有，设计见 DESIGN-openai-fingerprint-monitor.md）：按固定节奏轮流给每个 OpenAI OAuth 账号跑指纹测试，
// 回答原文长期留存；发现异常时对那一对加密采样、给其他账号各补测一次。只记录、不处置：不改调度、不改账号状态。
//
// 全部状态由一个工作协程推进（mu 保护，状态接口读快照）；每次变更后把涉及的各行按最新状态整体写库，写不成就留着下次重写。

const (
	kongFPMFastPhase       = 3 * time.Hour
	kongFPMFastInterval    = 30 * time.Minute
	kongFPMSlowInterval    = 2 * time.Hour
	kongFPMStopTracking    = 12 * time.Hour
	kongFPMUnverified      = 24 * time.Hour
	kongFPMFanoutCooldown  = 6 * time.Hour
	kongFPMFanoutExpiry    = 6 * time.Hour
	kongFPMBusyRetry       = 10 * time.Minute
	kongFPMSkipRetry       = time.Hour
	kongFPMReadMaxAge      = time.Hour
	kongFPMScopeEvery      = 5 * time.Minute
	kongFPMIdleWake        = time.Minute
	kongFPMRecentEvents    = 72 * time.Hour
	kongFPMPersistTimeout  = 10 * time.Second
	kongFPMJitter          = 0.10
	kongFPMRecoverRetry    = time.Minute
	kongFPMLoadTimeout     = 30 * time.Second
	kongFPMAccountTimeout  = 30 * time.Second
	kongFPMQuotaReadBudget = 60 * time.Second
)

// kongFPMAccounts 是巡测读账号的面。
type kongFPMAccounts interface {
	ListByPlatform(ctx context.Context, platform string) ([]Account, error)
	GetByID(ctx context.Context, id int64) (*Account, error)
}

// kongFPMQuota 读一个账号的额度：查上游用量接口、写回账号读数，返回这次的响应。
type kongFPMQuota interface {
	Read(ctx context.Context, account *Account) (*OpenAIQuotaUsage, error)
}

// kongFPMTester 是巡测用到的测试器能力。
type kongFPMTester interface {
	BeginFor(ctx context.Context, accountID int64, model, origin string) (kongFPMRun, error)
}

// kongFPMRun 是取得了执行权的一次测试。
type kongFPMRun interface {
	ID() string
	Account() *Account
	// Bank 是这次测试用的指纹库：开测时写进 context.library，测完按它归类。
	Bank() *KongFingerprintBank
	SetContext(map[string]any)
	Execute(ctx context.Context, emit func(KongFingerprintTestEvent))
	Summary() KongFingerprintRunSummary
	Abort()
}

type kongFPMTesterAdapter struct{ t *KongFingerprintTester }

func (a kongFPMTesterAdapter) BeginFor(ctx context.Context, accountID int64, model, origin string) (kongFPMRun, error) {
	run, err := a.t.BeginFor(ctx, accountID, model, origin)
	if err != nil {
		return nil, err
	}
	return run, nil
}

type kongFPMKey struct {
	AccountID int64
	Model     string
}

// kongFPMDue 是一次到期：这一对此刻满足了平时时隙、追踪，或两者。
type kongFPMDue struct {
	key   kongFPMKey
	base  bool
	track bool
	// slotID 是选中时满足的平时时隙，开测前据此确认它还是当前、还没过期的那一个。
	slotID string
	// interrupted：这次测试因停机被取消（重启补归类时才会有），平时时隙记为"中断"。
	interrupted bool
}

type kongFPMDirty struct {
	pairs    map[kongFPMKey]*KongFPMPair
	slots    map[string]*KongFPMSlot
	episodes map[string]*KongFPMEpisode
	reads    map[int64]*KongFPMRead
	cls      map[string]KongFPMEvidence
}

func newKongFPMDirty() kongFPMDirty {
	return kongFPMDirty{
		pairs: map[kongFPMKey]*KongFPMPair{}, slots: map[string]*KongFPMSlot{},
		episodes: map[string]*KongFPMEpisode{}, reads: map[int64]*KongFPMRead{}, cls: map[string]KongFPMEvidence{},
	}
}

func (d *kongFPMDirty) empty() bool {
	return len(d.pairs)+len(d.slots)+len(d.episodes)+len(d.reads)+len(d.cls) == 0
}

// KongFingerprintMonitor 是指纹巡测。
type KongFingerprintMonitor struct {
	cfg KongFingerprintMonitorConfig
	// banks 是指纹库句柄：开测前按现行库判断目标能不能测，重启补归类时回报名对照用现行库。
	banks    *KongFingerprintBanks
	tester   kongFPMTester
	accounts kongFPMAccounts
	quota    kongFPMQuota
	store    KongFPMStore
	now      func() time.Time
	jitter   func() float64 // [0, 1)
	newID    func() string

	mu       sync.Mutex
	ready    bool
	pairs    map[kongFPMKey]*KongFPMPair
	slots    map[string]*KongFPMSlot
	episodes map[string]*KongFPMEpisode
	reads    map[int64]*KongFPMRead
	// fanoutAt 是各模型最近一次开扩散检查的时刻（含已移出的对开的），6 小时冷却按它算。
	fanoutAt map[string]time.Time
	// removedFanout 是已移出的对开扩散的时刻：同一对重新纳入时带回去，它是冷却在库里的唯一来源。
	removedFanout map[kongFPMKey]time.Time
	scopeAt       time.Time
	dirty         kongFPMDirty

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

// NewKongFingerprintMonitor 创建巡测。目标能不能在现行指纹库上测不影响创建与启动：每次开测前按现行库判断，测不了的跳过
// （KongFPMSkipNotInBank）。tester 为空（指纹测试不可用）时返回错误，调用方据此不启动。
func NewKongFingerprintMonitor(cfg KongFingerprintMonitorConfig, tester *KongFingerprintTester, accounts kongFPMAccounts,
	quota kongFPMQuota, store KongFPMStore) (*KongFingerprintMonitor, error) {
	if tester == nil {
		return nil, errors.New("指纹测试器不可用")
	}
	return newKongFingerprintMonitor(cfg, tester.banks, kongFPMTesterAdapter{tester}, accounts, quota, store), nil
}

func newKongFingerprintMonitor(cfg KongFingerprintMonitorConfig, banks *KongFingerprintBanks, tester kongFPMTester,
	accounts kongFPMAccounts, quota kongFPMQuota, store KongFPMStore) *KongFingerprintMonitor {
	ctx, cancel := context.WithCancel(context.Background())
	return &KongFingerprintMonitor{
		cfg: cfg, banks: banks, tester: tester, accounts: accounts, quota: quota, store: store,
		now: time.Now, jitter: rand.Float64, newID: func() string { return uuid.NewString() },
		pairs: map[kongFPMKey]*KongFPMPair{}, slots: map[string]*KongFPMSlot{},
		episodes: map[string]*KongFPMEpisode{}, reads: map[int64]*KongFPMRead{}, fanoutAt: map[string]time.Time{},
		removedFanout: map[kongFPMKey]time.Time{},
		dirty:         newKongFPMDirty(), ctx: ctx, cancel: cancel, done: make(chan struct{}),
	}
}

// kongFPMRunning 是已启动的巡测，进程退出时由 StopKongFingerprintMonitor 停止。
var kongFPMRunning atomic.Pointer[KongFingerprintMonitor]

// Start 启动工作协程：先读回状态、补归类，再开始排程。指纹库状态里的巡测一项从此按现行库算。
func (m *KongFingerprintMonitor) Start() {
	slog.Info("kong fingerprint monitor: 启动", "models", m.cfg.Models, "interval", m.cfg.Interval.String(), "novelty", m.cfg.Novelty)
	m.banks.attach(KongFPConsumerMonitor, m.cfg.validate)
	kongFPMRunning.Store(m)
	go m.loop()
}

// Stop 停止工作协程并等它退出；进行中的测试随之取消，重启后按库里的记录补归类。
func (m *KongFingerprintMonitor) Stop() {
	if m == nil {
		return
	}
	m.cancel()
	<-m.done
}

// StopKongFingerprintMonitor 在进程退出时停止已启动的巡测（没启动时什么都不做）。
func StopKongFingerprintMonitor() {
	if m := kongFPMRunning.Swap(nil); m != nil {
		m.Stop()
	}
}

func (m *KongFingerprintMonitor) loop() {
	defer close(m.done)
	// 退出前把待写的再写一次（例如测试被取消前刚读到的额度快照）；进行中的测试留给重启补归类。
	defer func() {
		m.mu.Lock()
		m.flushLocked()
		m.mu.Unlock()
	}()
	for !m.recover() {
		if !m.sleep(kongFPMRecoverRetry) {
			return
		}
	}
	for m.ctx.Err() == nil {
		now := m.now()
		if now.Sub(m.scopeAt) >= kongFPMScopeEvery {
			m.refreshScope(now)
		}
		m.mu.Lock()
		m.maintainLocked(now)
		m.flushLocked()
		due, wait := m.nextLocked(now)
		m.mu.Unlock()
		if due == nil {
			if wait <= 0 || wait > kongFPMIdleWake {
				wait = kongFPMIdleWake
			}
			if !m.sleep(wait) {
				return
			}
			continue
		}
		m.attempt(*due)
	}
}

func (m *KongFingerprintMonitor) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-m.ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// recover 读回状态、补归类没来得及提交的测试、结束中断的时隙、移出已不在配置里的模型。读不到时返回 false，稍后再试。
func (m *KongFingerprintMonitor) recover() bool {
	ctx, cancel := context.WithTimeout(m.ctx, kongFPMLoadTimeout)
	defer cancel()
	loaded, err := m.store.LoadMonitorState(ctx)
	if err != nil {
		slog.Warn("kong fingerprint monitor: 读回巡测状态失败，稍后重试", "error", err)
		return false
	}
	tests, err := m.store.UnclassifiedMonitorTests(ctx)
	if err != nil {
		slog.Warn("kong fingerprint monitor: 读未归类的巡测测试失败，稍后重试", "error", err)
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range loaded.Pairs {
		p := loaded.Pairs[i]
		key := kongFPMKey{p.AccountID, p.Model}
		if p.FanoutOpenedAt != nil && p.FanoutOpenedAt.After(m.fanoutAt[p.Model]) {
			m.fanoutAt[p.Model] = *p.FanoutOpenedAt
		}
		if p.RemovedAt != nil {
			if p.FanoutOpenedAt != nil {
				m.removedFanout[key] = *p.FanoutOpenedAt
			}
			continue
		}
		m.pairs[key] = &p
	}
	for i := range loaded.Slots {
		s := loaded.Slots[i]
		m.slots[s.ID] = &s
	}
	for i := range loaded.Episodes {
		e := loaded.Episodes[i]
		m.episodes[e.ID] = &e
	}
	for i := range loaded.Reads {
		r := loaded.Reads[i]
		m.reads[r.AccountID] = &r
	}
	configured := map[string]bool{}
	for _, model := range m.cfg.Models {
		configured[model] = true
	}
	// 开测前的写库必须写成才发挑战，所以这里的测试都有落库的对与时隙绑定，每一对最多一次（之后的开测会连同它的归类一起写库）。
	// 按开始时刻逐个补归类；状态按各自的收尾时刻推进，开扩散、段的结束等时刻都是当时的，不是重启的时刻。指纹结论是否指向
	// 未发布类按这次测试 context.library 里的名单判断，回报名对照用现行库（与这次测试的库不同时依据里注明）。
	bank := m.banks.Current()
	sort.SliceStable(tests, func(i, j int) bool { return tests[i].Facts.StartedAt.Before(tests[j].Facts.StartedAt) })
	for _, st := range tests {
		key := kongFPMKey{st.AccountID, st.Facts.Target}
		ev := kongFPMClassify(bank, st.Facts)
		due := kongFPMDue{key: key, interrupted: st.Facts.Execution == KongFingerprintExecCancelled}
		if p := m.pairs[key]; p != nil {
			if s := m.slots[p.SlotID]; s != nil && s.EndedAt == nil && s.VerificationID == st.Facts.TestID {
				due.base = true
			}
		}
		for _, k := range st.Kinds {
			if k == "observe" || k == "fanout" {
				due.track = true
			}
		}
		at := st.FinishedAt
		if at.IsZero() {
			at = st.Facts.StartedAt
		}
		m.applyLocked(due, ev, at)
		slog.Info("kong fingerprint monitor: 补归类重启前测完的测试", "account_id", st.AccountID, "model", st.Facts.Target,
			"test_id", st.Facts.TestID, "category", ev.Category)
	}
	now := m.now()
	// 还绑定着测试的时隙：那次测试在进程退出时没测完，按"中断"结束，不重新测；下一个时隙从那次开测起排。
	for _, p := range m.pairs {
		s := m.slots[p.SlotID]
		if s == nil || s.VerificationID == "" || s.EndedAt != nil {
			continue
		}
		// 结束时刻不晚于这个时隙的截止线：进程哪一刻退出不知道，网关停着的那段时间不算进这个时隙。
		m.endSlotLocked(s, "interrupted", kongFPMEarlier(now, s.PlannedAt.Add(m.cfg.Interval)))
		started := s.PlannedAt
		if s.StartedAt != nil {
			started = *s.StartedAt
		}
		m.newSlotLocked(p, m.skipAhead(started.Add(m.jittered()), now), now)
		m.markPair(p)
	}
	for key, p := range m.pairs {
		if !configured[key.Model] {
			m.removePairLocked(key, p, now)
		}
	}
	m.ready = true
	m.flushLocked()
	slog.Info("kong fingerprint monitor: 状态已读回", "pairs", len(m.pairs), "open_episodes", m.openEpisodesLocked(), "reclassified", len(tests))
	return true
}

func (m *KongFingerprintMonitor) openEpisodesLocked() int {
	n := 0
	for _, e := range m.episodes {
		if e.EndedAt == nil {
			n++
		}
	}
	return n
}

// refreshScope 按账号与目标模型算出范围，新纳入的建第一个时隙，离开范围的结束时隙与进行中的段。
func (m *KongFingerprintMonitor) refreshScope(now time.Time) {
	ctx, cancel := context.WithTimeout(m.ctx, kongFPMAccountTimeout)
	accounts, err := m.accounts.ListByPlatform(ctx, PlatformOpenAI)
	cancel()
	if err != nil {
		slog.Warn("kong fingerprint monitor: 读账号列表失败，沿用上一次的范围", "error", err)
		m.scopeAt = now
		return
	}
	in := map[kongFPMKey]bool{}
	for i := range accounts {
		if !kongFPMInScope(&accounts[i]) {
			continue
		}
		for _, model := range m.cfg.Models {
			in[kongFPMKey{accounts[i].ID, model}] = true
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.scopeAt = now
	for key := range in {
		if m.pairs[key] == nil {
			p := &KongFPMPair{AccountID: key.AccountID, Model: key.Model, IncludedAt: now}
			if at, ok := m.removedFanout[key]; ok {
				p.FanoutOpenedAt = &at
				delete(m.removedFanout, key)
			}
			m.pairs[key] = p
			m.newSlotLocked(p, now.Add(time.Duration(m.jitter()*float64(m.cfg.Interval))), now)
			m.markPair(p)
		}
	}
	for key, p := range m.pairs {
		if !in[key] {
			m.removePairLocked(key, p, now)
		}
	}
}

// removePairLocked 把一对移出巡测：未结束的时隙以"移出"结束，进行中的段以"停止巡测"结束。
func (m *KongFingerprintMonitor) removePairLocked(key kongFPMKey, p *KongFPMPair, now time.Time) {
	if s := m.slots[p.SlotID]; s != nil && s.EndedAt == nil {
		if s.VerificationID == "" && !now.Before(s.PlannedAt.Add(m.cfg.Interval)) {
			m.expireSlotLocked(s) // 移出之前就已过期（网关停着时），照过期记，不拖到移出的时刻
		} else {
			m.endSlotLocked(s, "removed", now)
		}
	}
	if e := m.episodes[p.EpisodeID]; e != nil && e.EndedAt == nil {
		m.closeEpisodeLocked(e, "stopped", now)
	}
	p.RemovedAt, p.SlotID, p.EpisodeID, p.Tracking, p.FanoutPending, p.FanoutSince, p.TrackDue = &now, "", "", false, false, nil, nil
	if p.FanoutOpenedAt != nil {
		m.removedFanout[key] = *p.FanoutOpenedAt
	}
	m.markPair(p)
	delete(m.pairs, key)
}

// maintainLocked 处理只随时间发生的变化（逐对见 maintainPairLocked），并清掉内存里结束超过 3 天、已写进库的段。
func (m *KongFingerprintMonitor) maintainLocked(now time.Time) {
	for _, p := range m.pairs {
		m.maintainPairLocked(p, now)
	}
	for id, e := range m.episodes {
		if e.EndedAt != nil && now.Sub(*e.EndedAt) > kongFPMRecentEvents && m.dirty.episodes[id] == nil {
			delete(m.episodes, id)
		}
	}
}

// maintainPairLocked 按 now 结算一对只随时间发生的变化：时隙过期、扩散检查作废、追踪退回、复查中的段以"未能复查"结束。
// 开测前也对这一对调一次：选中之后读账号、读额度、取执行权都要时间，期间可能跨过这些期限。
func (m *KongFingerprintMonitor) maintainPairLocked(p *KongFPMPair, now time.Time) {
	if m.slots[p.SlotID] == nil {
		// 没有未结束的时隙（不应发生，防止这一对从此没有平时测试）：在一个间隔内随机定一个。
		m.newSlotLocked(p, now.Add(time.Duration(m.jitter()*float64(m.cfg.Interval))), now)
		m.markPair(p)
	}
	if s := m.slots[p.SlotID]; s != nil && s.VerificationID == "" && s.EndedAt == nil && !now.Before(s.PlannedAt.Add(m.cfg.Interval)) {
		m.expireSlotLocked(s)
		m.newSlotLocked(p, m.skipAhead(s.PlannedAt.Add(m.cfg.Interval), now), now)
		m.markPair(p)
	}
	if p.FanoutPending && p.FanoutSince != nil && now.Sub(*p.FanoutSince) >= kongFPMFanoutExpiry {
		p.FanoutPending, p.FanoutSince = false, nil
		if !p.Tracking {
			p.TrackDue = nil
		}
		m.markPair(p)
	}
	e := m.episodes[p.EpisodeID]
	if e == nil || e.EndedAt != nil {
		return
	}
	quiet := now.Sub(e.LastValidAt)
	if p.Tracking && quiet >= kongFPMStopTracking {
		p.Tracking = false
		if !p.FanoutPending {
			p.TrackDue = nil
		}
		m.markPair(p)
	}
	if e.ShownAt == nil && quiet >= kongFPMUnverified {
		// 结束时刻记期限（最后一次有效结果 + 24 小时），网关停着时不拖到重启。
		m.closeEpisodeLocked(e, "unverified", kongFPMEarlier(now, e.LastValidAt.Add(kongFPMUnverified)))
		p.EpisodeID, p.NormalStreak, p.Tracking = "", 0, false
		if !p.FanoutPending {
			p.TrackDue = nil
		}
		m.markPair(p)
	}
}

// expireSlotLocked 让一个没开测、过了截止线的时隙以"跳过"结束。结束时刻记截止线（原定时刻 + T），不是发现它过期的时刻：
// 网关停着时那段时间按"无记录"导出。
func (m *KongFingerprintMonitor) expireSlotLocked(s *KongFPMSlot) {
	if s.LastSkip == "" {
		s.LastSkip = "not_attempted"
	}
	m.endSlotLocked(s, "skipped", s.PlannedAt.Add(m.cfg.Interval))
}

// skipAhead 从原定时刻 planned 起按 T 往后推，直到它的截止线还没过：网关停着跨过了几个间隔时，中间的时隙不补建（那段时间按
// "无记录"），从还没过期的那一个接着排。
func (m *KongFingerprintMonitor) skipAhead(planned, now time.Time) time.Time {
	for !now.Before(planned.Add(m.cfg.Interval)) {
		planned = planned.Add(m.cfg.Interval)
	}
	return planned
}

func kongFPMEarlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// nextLocked 取已到期里最早的一项（同时到期时追踪在前）；没有到期的返回离下一次到期还有多久。
func (m *KongFingerprintMonitor) nextLocked(now time.Time) (*kongFPMDue, time.Duration) {
	var best *kongFPMDue
	var bestAt time.Time
	var soonest time.Time
	consider := func(at time.Time) {
		if soonest.IsZero() || at.Before(soonest) {
			soonest = at
		}
	}
	for key, p := range m.pairs {
		var baseAt, trackAt time.Time
		if s := m.slots[p.SlotID]; s != nil && s.VerificationID == "" && s.EndedAt == nil {
			baseAt = s.DueAt
			consider(baseAt)
		}
		if (p.Tracking || p.FanoutPending) && p.TrackDue != nil {
			trackAt = *p.TrackDue
			consider(trackAt)
		}
		due := kongFPMDue{key: key, base: !baseAt.IsZero() && !baseAt.After(now), track: !trackAt.IsZero() && !trackAt.After(now),
			slotID: p.SlotID}
		if !due.base && !due.track {
			continue
		}
		at, isTrack := baseAt, false
		if due.track && (!due.base || !trackAt.After(baseAt)) {
			at, isTrack = trackAt, true
		}
		if best == nil || at.Before(bestAt) || at.Equal(bestAt) && isTrack && !best.track {
			d := due
			best, bestAt = &d, at
		}
	}
	if best != nil {
		return best, 0
	}
	if soonest.IsZero() {
		return nil, 0
	}
	return nil, soonest.Sub(now)
}

// attempt 尝试一次到期：先过测前条件，再取执行权、开测、归类、推进状态。
func (m *KongFingerprintMonitor) attempt(due kongFPMDue) {
	// 目标不能在现行指纹库上测（不在库里或是未发布类）：不读额度、不发挑战，照其他跳过原因推后，换上兼容的库后照常测。
	if !m.banks.Current().CanTarget(due.key.Model) {
		m.postpone(due, KongFPMSkipNotInBank, kongFPMSkipRetry)
		return
	}
	ctx, cancel := context.WithTimeout(m.ctx, kongFPMAccountTimeout)
	account, err := m.accounts.GetByID(ctx, due.key.AccountID)
	cancel()
	now := m.now()
	if err != nil || !kongFPMInScope(account) {
		m.postpone(due, KongFPMSkipAccountInvalid, kongFPMSkipRetry)
		return
	}
	if kongFPMRateLimited(account, now) {
		m.postpone(due, KongFPMSkipRateLimited, kongFPMSkipRetry)
		return
	}
	snap, reason := m.snapshot(account, now)
	if reason == "" {
		reason = kongFPMAdmit(account, snap, m.now())
	}
	if reason != "" {
		m.postpone(due, reason, kongFPMSkipRetry)
		return
	}
	// 取执行权时测试器会再读一次账号：给它同样的期限，卡住时不拖住唯一的工作协程。
	bctx, bcancel := context.WithTimeout(m.ctx, kongFPMAccountTimeout)
	run, err := m.tester.BeginFor(bctx, account.ID, due.key.Model, KongFingerprintOriginMonitor)
	bcancel()
	if errors.Is(err, ErrKongFingerprintBusy) {
		m.postpone(due, KongFPMSkipBusy, kongFPMBusyRetry)
		return
	}
	if errors.Is(err, ErrKongFingerprintTarget) {
		m.postpone(due, KongFPMSkipNotInBank, kongFPMSkipRetry) // 刚换上的库测不了这个目标
		return
	}
	if err != nil {
		m.postpone(due, KongFPMSkipAccountInvalid, kongFPMSkipRetry)
		return
	}
	// 执行权是在读额度之后取的，账号可能在这期间变了（例如恢复了调度）：用这次执行要用的账号再过一遍条件。
	account, now = run.Account(), m.now()
	switch {
	case !kongFPMInScope(account):
		reason = KongFPMSkipAccountInvalid
	case kongFPMRateLimited(account, now):
		reason = KongFPMSkipRateLimited
	case snap.Identity != kongFPMIdentity(account):
		// 读额度之后账号被重新授权成了别的上游账号：快照不是它的，下次重读。
		reason = KongFPMSkipQuotaUnknown
	default:
		reason = kongFPMAdmit(account, snap, now)
	}
	if reason != "" {
		run.Abort()
		m.postpone(due, reason, kongFPMSkipRetry)
		return
	}

	m.mu.Lock()
	p := m.pairs[due.key]
	var slot *KongFPMSlot
	if p != nil {
		// 选中之后过了一段时间：按此刻重新结算这一对（时隙过期、段以"未能复查"结束、扩散作废、追踪退回），再看选中的到期还在不在——
		// 平时只认选中的那个时隙，追踪只在还在观察期或待扩散检查时算。
		m.maintainPairLocked(p, now)
		slot = m.slots[p.SlotID]
		if due.base && (slot == nil || slot.ID != due.slotID || slot.VerificationID != "") {
			due.base = false
		}
		if due.track && !p.Tracking && !p.FanoutPending {
			due.track = false
		}
	}
	if p == nil || !due.base && !due.track {
		m.mu.Unlock()
		run.Abort()
		return
	}
	run.SetContext(m.testContextLocked(snap, due, slot, run.Bank()))
	// 开测先写库：这次尝试、时隙的绑定与开测时刻、执行掉的扩散检查、观察期的下一次到期，测到一半退出也不重发。写不成就不开测，
	// 推后再试——发出去的挑战都有落库的归属，之前积压的状态也随这次一起写进去。
	prevAttempt, prevFanout, prevSince, prevTrack := p.LastAttemptAt, p.FanoutPending, p.FanoutSince, p.TrackDue
	started := now
	p.LastAttemptAt = &started
	if due.base {
		slot.VerificationID, slot.StartedAt = run.ID(), &started
		slot.Attempts++
		m.dirty.slots[slot.ID] = slot
	}
	if due.track && p.FanoutPending {
		p.FanoutPending, p.FanoutSince = false, nil
	}
	if next := m.trackNextLocked(p, started); next != nil {
		p.TrackDue = next
	}
	m.markPair(p)
	if !m.flushLocked() {
		p.LastAttemptAt, p.FanoutPending, p.FanoutSince, p.TrackDue = prevAttempt, prevFanout, prevSince, prevTrack
		if due.base {
			slot.VerificationID, slot.StartedAt = "", nil
			slot.Attempts--
		}
		m.mu.Unlock()
		run.Abort()
		m.postpone(due, KongFPMSkipStateWriteFailed, kongFPMBusyRetry)
		return
	}
	m.mu.Unlock()

	run.Execute(m.ctx, func(KongFingerprintTestEvent) {})
	sum := run.Summary()
	r := sum.Result
	if r == nil {
		return // 没走到收尾（不应发生）：重启后按库里的记录补归类
	}
	// 停机时被取消的也在这里归类：内存里的摘要比库里全（某一份写库失败时库里少那一份），平时时隙记为"中断"。
	// 归类用这次测试的那份库：进行中换了库，这次照旧按开测时的库归类。
	due.interrupted = r.Execution == KongFingerprintExecCancelled
	bank := run.Bank()
	facts := KongFPMTestFacts{
		TestID: sum.TestID, StartedAt: sum.StartedAt, Target: due.key.Model,
		FingerprintDecided: sum.FingerprintDecided, Parts: sum.Parts, Threshold: m.cfg.Novelty,
		Execution: r.Execution, Verdict: r.Verdict, EndReason: r.EndReason,
		Unreleased: bank.Unreleased(), LibraryDigest: bank.Digest(),
		Beta1: bank.beta1, Tau: bank.tau,
	}
	ev := kongFPMClassify(bank, facts)
	m.mu.Lock()
	m.applyLocked(due, ev, m.now())
	m.flushLocked()
	m.mu.Unlock()
	if ev.Anomaly() {
		slog.Warn("kong fingerprint monitor: 测出异常", "account_id", due.key.AccountID, "model", due.key.Model,
			"category", ev.Category, "switched_to", ev.SwitchedTo, "signals", ev.Signals, "test_id", ev.TestID)
	}
}

// snapshot 取这个账号 1 小时内的准入快照，没有就读一次额度（同一账号 1 小时最多一次，读失败也算一次）。
func (m *KongFingerprintMonitor) snapshot(account *Account, now time.Time) (KongFPMSnapshot, string) {
	m.mu.Lock()
	r := m.reads[account.ID]
	m.mu.Unlock()
	identity := kongFPMIdentity(account)
	// 1 小时内读过就复用；账号被重新授权成了别的上游账号时那份快照不是它的，重读。
	if r == nil || now.Sub(r.ReadAt) >= kongFPMReadMaxAge || r.Snapshot != nil && r.Snapshot.Identity != identity {
		ctx, cancel := context.WithTimeout(m.ctx, kongFPMQuotaReadBudget)
		usage, err := m.quota.Read(ctx, account)
		cancel()
		at := m.now()
		r = &KongFPMRead{AccountID: account.ID, ReadAt: at, OK: err == nil}
		if err != nil {
			r.Error = err.Error()
			slog.Info("kong fingerprint monitor: 读额度失败，这次跳过", "account_id", account.ID, "proxy_id", account.ProxyID, "error", err)
		} else {
			s := kongFPMSnapshotFrom(account.Extra, usage, at)
			s.Identity = identity
			r.Snapshot = &s
		}
		m.mu.Lock()
		m.reads[account.ID] = r
		m.dirty.reads[account.ID] = r
		m.mu.Unlock()
	}
	if !r.OK || r.Snapshot == nil {
		return KongFPMSnapshot{}, KongFPMSkipQuotaReadFailed
	}
	return *r.Snapshot, ""
}

// testContextLocked 是巡测附在测试行 context 里的内容（账号的套餐、订阅期末与是否可调度由测试器写）；library 是这次测试
// 用的库版本，含未发布类名单，重启补归类按它判断。
func (m *KongFingerprintMonitor) testContextLocked(snap KongFPMSnapshot, due kongFPMDue, slot *KongFPMSlot,
	bank *KongFingerprintBank) map[string]any {
	var kinds []string
	if due.base {
		kinds = append(kinds, "base")
	}
	if due.track {
		if p := m.pairs[due.key]; p != nil && p.FanoutPending && !p.Tracking {
			kinds = append(kinds, "fanout")
		} else {
			kinds = append(kinds, "observe")
		}
	}
	lib := bank.Version()
	lib["beta1"], lib["tau"] = bank.beta1, bank.tau
	c := map[string]any{
		"quota":             snap,
		"slots":             kinds,
		"novelty_threshold": m.cfg.Novelty,
		"library":           lib,
	}
	if due.base && slot != nil {
		c["slot_id"], c["slot_planned_at"] = slot.ID, slot.PlannedAt
	}
	return c
}

// postpone 记下这一次没测成：时隙与追踪推后。
func (m *KongFingerprintMonitor) postpone(due kongFPMDue, reason string, after time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.pairs[due.key]
	if p == nil {
		return
	}
	now := m.now()
	at := now.Add(after)
	p.LastAttemptAt = &now
	if due.base {
		if s := m.slots[p.SlotID]; s != nil && s.EndedAt == nil {
			s.Attempts++
			s.LastSkip = reason
			s.DueAt = at
			m.dirty.slots[s.ID] = s
		}
	}
	if due.track {
		p.TrackDue = &at
	}
	m.markPair(p)
	m.flushLocked()
}

// applyLocked 按一次测试的归类推进这一对的状态（§2、§3.3）。
func (m *KongFingerprintMonitor) applyLocked(due kongFPMDue, ev KongFPMEvidence, now time.Time) {
	m.dirty.cls[ev.TestID] = ev
	p := m.pairs[due.key]
	if p == nil {
		return
	}
	start := ev.At
	p.LastAttemptAt, p.LastTestID = &start, ev.TestID
	if ev.Category != KongFPMCategoryUnmeasured {
		p.LastValidAt, p.LastCategory = &start, ev.Category
	}
	if due.base {
		if s := m.slots[p.SlotID]; s != nil && s.EndedAt == nil && s.VerificationID == ev.TestID {
			s.Category = ev.Category
			outcome := "tested"
			if due.interrupted {
				outcome = "interrupted"
			}
			m.endSlotLocked(s, outcome, now)
			m.newSlotLocked(p, start.Add(m.jittered()), now)
		}
	}
	if due.track && p.FanoutPending {
		p.FanoutPending, p.FanoutSince = false, nil
	}

	e := m.episodes[p.EpisodeID]
	if e != nil && e.EndedAt != nil {
		e = nil
	}
	switch {
	case ev.Anomaly():
		if e == nil {
			e = &KongFPMEpisode{ID: m.newID(), AccountID: p.AccountID, Model: p.Model, StartedAt: start}
			m.episodes[e.ID] = e
			p.EpisodeID = e.ID
			m.fanoutLocked(p, now)
		}
		ev.EpisodeID = e.ID
		e.Tests++
		e.Anomalies++
		e.LastValidAt = start
		m.updateShownLocked(e, ev)
		p.NormalStreak, p.Tracking = 0, true
	case ev.Category == KongFPMCategoryNormal && e != nil:
		ev.EpisodeID = e.ID
		e.Tests++
		e.LastValidAt = start
		p.NormalStreak++
		if p.NormalStreak >= 2 {
			m.closeEpisodeLocked(e, "recovered", now)
			p.EpisodeID, p.NormalStreak, p.Tracking = "", 0, false
			e = nil
		}
	case e != nil:
		ev.EpisodeID = e.ID
		e.Tests++
	}
	m.dirty.cls[ev.TestID] = ev
	if e != nil {
		m.dirty.episodes[e.ID] = e
	}

	switch {
	case p.Tracking && e != nil:
		p.TrackDue = m.trackNextLocked(p, start)
	case p.FanoutPending:
	default:
		p.TrackDue = nil
	}
	m.markPair(p)
}

// trackNextLocked 是观察期里从 at 这次尝试起的下一次追踪（§2.2）：段开始 3 小时内每 30 分钟，之后每 2 小时。不在观察期返回 nil。
func (m *KongFingerprintMonitor) trackNextLocked(p *KongFPMPair, at time.Time) *time.Time {
	e := m.episodes[p.EpisodeID]
	if !p.Tracking || e == nil || e.EndedAt != nil {
		return nil
	}
	next := at.Add(kongFPMSlowInterval)
	if at.Before(e.StartedAt.Add(kongFPMFastPhase)) {
		next = at.Add(kongFPMFastInterval)
	}
	return &next
}

// updateShownLocked 在一次异常之后更新显示中的结论：降智一次就显示；与上一次异常归类相同（指向同一个模型）就显示
// 这个归类；已有至少 2 次异常而还没有结论时显示"检查结果多次异常"。
func (m *KongFingerprintMonitor) updateShownLocked(e *KongFPMEpisode, ev KongFPMEvidence) {
	prev := e.LastAnomaly
	e.LastAnomaly = &ev
	var next *KongFPMShown
	switch {
	case ev.Category == KongFPMCategoryDowngrade:
		next = &KongFPMShown{Category: ev.Category}
	case prev != nil && prev.Category == ev.Category && prev.SwitchedTo == ev.SwitchedTo:
		next = &KongFPMShown{Category: ev.Category, SwitchedTo: ev.SwitchedTo}
	case e.Anomalies >= 2 && e.Shown == nil:
		next = &KongFPMShown{Category: KongFPMCategoryRepeated}
	}
	if next == nil {
		return
	}
	next.Evidence, next.Since = ev, ev.At
	if cur := e.Shown; cur != nil {
		if cur.Category == next.Category && cur.SwitchedTo == next.SwitchedTo {
			next.Since = cur.Since
		} else {
			old := *cur
			until := ev.At
			old.Until = &until
			e.History = append(e.History, old)
		}
	}
	e.Shown = next
	if e.ShownAt == nil {
		at := ev.At
		e.ShownAt = &at
	}
}

// fanoutLocked 在一段异常开始时，若这个模型 6 小时内没开过扩散检查，就给其他没有进行中的段的对各排一次。
func (m *KongFingerprintMonitor) fanoutLocked(p *KongFPMPair, now time.Time) {
	if at, ok := m.fanoutAt[p.Model]; ok && now.Sub(at) < kongFPMFanoutCooldown {
		return
	}
	m.fanoutAt[p.Model] = now
	opened := now
	p.FanoutOpenedAt = &opened
	for _, q := range m.pairs {
		if q == p || q.Model != p.Model || q.EpisodeID != "" {
			continue
		}
		since := now
		q.FanoutPending, q.FanoutSince = true, &since
		if q.TrackDue == nil || q.TrackDue.After(now) {
			due := now
			q.TrackDue = &due
		}
		m.markPair(q)
	}
}

func (m *KongFingerprintMonitor) closeEpisodeLocked(e *KongFPMEpisode, reason string, now time.Time) {
	at := now
	e.EndedAt, e.EndReason = &at, reason
	m.dirty.episodes[e.ID] = e
}

func (m *KongFingerprintMonitor) endSlotLocked(s *KongFPMSlot, outcome string, now time.Time) {
	at := now
	s.EndedAt, s.Outcome = &at, outcome
	m.dirty.slots[s.ID] = s
	delete(m.slots, s.ID)
}

func (m *KongFingerprintMonitor) newSlotLocked(p *KongFPMPair, planned, now time.Time) {
	s := &KongFPMSlot{ID: m.newID(), AccountID: p.AccountID, Model: p.Model, CreatedAt: now, PlannedAt: planned, DueAt: planned}
	m.slots[s.ID] = s
	m.dirty.slots[s.ID] = s
	p.SlotID = s.ID
}

func (m *KongFingerprintMonitor) jittered() time.Duration {
	return time.Duration(float64(m.cfg.Interval) * (1 + kongFPMJitter*(2*m.jitter()-1)))
}

func (m *KongFingerprintMonitor) markPair(p *KongFPMPair) {
	m.dirty.pairs[kongFPMKey{p.AccountID, p.Model}] = p
}

// flushLocked 把待写的各行按此刻的最新状态在一个事务里写库；写不成就留着，下次连同新的变化一起重写。返回是否都已写进库。
func (m *KongFingerprintMonitor) flushLocked() bool {
	if m.dirty.empty() {
		return true
	}
	b := &KongFPMBatch{Classifications: map[string]KongFPMEvidence{}}
	for _, p := range m.dirty.pairs {
		b.Pairs = append(b.Pairs, *p)
	}
	for _, s := range m.dirty.slots {
		b.Slots = append(b.Slots, *s)
	}
	for _, e := range m.dirty.episodes {
		b.Episodes = append(b.Episodes, *e)
	}
	for _, r := range m.dirty.reads {
		b.Reads = append(b.Reads, *r)
	}
	for id, ev := range m.dirty.cls {
		b.Classifications[id] = ev
	}
	ctx, cancel := context.WithTimeout(context.Background(), kongFPMPersistTimeout)
	defer cancel()
	if err := m.store.SaveMonitorBatch(ctx, b); err != nil {
		slog.Warn("kong fingerprint monitor: 写巡测状态失败，稍后按最新状态重写", "error", err,
			"pairs", len(b.Pairs), "slots", len(b.Slots), "episodes", len(b.Episodes))
		return false
	}
	m.dirty = newKongFPMDirty()
	return true
}

// Status 是状态接口的内容（读内存）；指纹库一块由 handler 补上。
func (m *KongFingerprintMonitor) Status() KongFPMStatus {
	if m == nil {
		return KongFPMStatus{GeneratedAt: time.Now().UTC(), Accounts: []KongFPMAccountStatus{}, Recent: []KongFPMEvent{}}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	recent := m.cfg.Interval + time.Hour
	st := KongFPMStatus{
		Enabled: true, Ready: m.ready, Models: m.cfg.Models, IntervalHours: m.cfg.Interval.Hours(),
		NoveltyThreshold: m.cfg.Novelty, GeneratedAt: now.UTC(),
		Coverage: KongFPMCoverage{RecentHours: recent.Hours(), Skipping: map[string]int{}},
		Accounts: []KongFPMAccountStatus{}, Recent: []KongFPMEvent{},
	}
	byAccount := map[int64]*KongFPMAccountStatus{}
	for _, p := range m.pairs {
		ps := KongFPMPairStatus{Model: p.Model, State: "normal", LastAttemptAt: p.LastAttemptAt, LastValidAt: p.LastValidAt,
			LastCategory: p.LastCategory}
		if s := m.slots[p.SlotID]; s != nil {
			at := s.DueAt
			ps.NextBaseAt = &at
			if s.VerificationID == "" {
				ps.SkipReason = s.LastSkip // 已经开测的不算正在被跳过
			}
		}
		if (p.Tracking || p.FanoutPending) && p.TrackDue != nil {
			at := *p.TrackDue
			ps.NextTrackAt = &at
		}
		st.Coverage.Pairs++
		if p.LastValidAt != nil && now.Sub(*p.LastValidAt) <= recent {
			st.Coverage.CheckedRecently++
		}
		if ps.SkipReason != "" {
			st.Coverage.Skipping[ps.SkipReason]++
		}
		if e := m.episodes[p.EpisodeID]; e != nil && e.EndedAt == nil {
			ep := *e
			ps.Episode = &ep
			ps.Stale = now.Sub(e.LastValidAt) >= kongFPMStopTracking
			if e.Shown != nil {
				ps.State, ps.Shown, ps.ShownAt = "shown", e.Shown, e.ShownAt
				st.Coverage.Shown++
			} else {
				ps.State = "watching"
				st.Coverage.Watching++
				if ps.Stale {
					st.Coverage.WatchingStale++
				}
			}
		}
		a := byAccount[p.AccountID]
		if a == nil {
			a = &KongFPMAccountStatus{AccountID: p.AccountID}
			byAccount[p.AccountID] = a
		}
		a.Models = append(a.Models, ps)
	}
	for _, a := range byAccount {
		sort.Slice(a.Models, func(i, j int) bool { return a.Models[i].Model < a.Models[j].Model })
		st.Accounts = append(st.Accounts, *a)
	}
	sort.Slice(st.Accounts, func(i, j int) bool { return st.Accounts[i].AccountID < st.Accounts[j].AccountID })
	st.Recent = m.recentEventsLocked(now)
	return st
}

// recentEventsLocked 是最近 3 天显示过的段的事件，各按自己的时刻筛选，新的在前。
func (m *KongFingerprintMonitor) recentEventsLocked(now time.Time) []KongFPMEvent {
	out := []KongFPMEvent{}
	within := func(t time.Time) bool { return now.Sub(t) <= kongFPMRecentEvents }
	for _, e := range m.episodes {
		if e.ShownAt == nil {
			continue
		}
		base := KongFPMEvent{AccountID: e.AccountID, Model: e.Model, EpisodeID: e.ID, StartedAt: e.StartedAt,
			Tests: e.Tests, Anomalies: e.Anomalies}
		shownSeq := append(append([]KongFPMShown{}, e.History...), *e.Shown)
		if within(*e.ShownAt) {
			ev := base
			ev.Kind, ev.At = "shown", *e.ShownAt
			first := shownSeq[0]
			ev.Shown = &first
			out = append(out, ev)
		}
		for i := 1; i < len(shownSeq); i++ {
			if shownSeq[i-1].Until == nil || !within(*shownSeq[i-1].Until) {
				continue
			}
			ev := base
			cur, prev := shownSeq[i], shownSeq[i-1]
			ev.Kind, ev.At, ev.Shown, ev.Previous = "changed", *prev.Until, &cur, &prev
			out = append(out, ev)
		}
		if e.EndedAt != nil && within(*e.EndedAt) {
			ev := base
			last := *e.Shown
			ev.Kind, ev.At, ev.Shown, ev.EndReason = "ended", *e.EndedAt, &last, e.EndReason
			out = append(out, ev)
		}
	}
	// 同一时刻的（例如移出一个模型时一起结束的段）按账号、模型、事件排，页面每次看到的先后一样。
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if !a.At.Equal(b.At) {
			return a.At.After(b.At)
		}
		if a.AccountID != b.AccountID {
			return a.AccountID < b.AccountID
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		return a.Kind < b.Kind
	})
	return out
}
