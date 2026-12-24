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
	BuildInitialRecord(startedAt time.Time) *KongFingerprintTestRecord
	MarkPreInserted(startedAt time.Time)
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
	pairs       map[kongFPMKey]*KongFPMPair
	slots       map[string]*KongFPMSlot
	episodes    map[string]*KongFPMEpisode
	reads       map[int64]*KongFPMRead
	cls         map[string]KongFPMEvidence
	meta        *KongFPMMeta
	identities  map[int64]string
	finishTests map[string]*KongFingerprintTestRecord
}

func newKongFPMDirty() kongFPMDirty {
	return kongFPMDirty{
		pairs: map[kongFPMKey]*KongFPMPair{}, slots: map[string]*KongFPMSlot{},
		episodes: map[string]*KongFPMEpisode{}, reads: map[int64]*KongFPMRead{},
		cls: map[string]KongFPMEvidence{}, identities: map[int64]string{},
		finishTests: map[string]*KongFingerprintTestRecord{},
	}
}

func (d *kongFPMDirty) empty() bool {
	return len(d.pairs)+len(d.slots)+len(d.episodes)+len(d.reads)+len(d.cls)+len(d.identities)+len(d.finishTests) == 0 && d.meta == nil
}

// kongFPMPendingEvent 是尚未落库提交的本段有序事件（测试、身份硬边界、大类硬边界或关闭），
// 保证存活重试、换库刷新、硬边界与崩溃重启始终按同一业务时序结算。
type kongFPMPendingEvent struct {
	kind           string // "test" | "identity_cut" | "category_cut"
	at             time.Time
	test           *KongFPMReplayTest
	probeUncertain bool
	trigger        string
}

// kongFPMPendingInit 记录开测事务响应丢失且 TestExists 暂不可达的绑定，核实前阻止重复开测与 UPSERT 覆盖。
type kongFPMPendingInit struct {
	vid         string
	due         kongFPMDue
	pair        *KongFPMPair
	slotID      string
	started     time.Time
	prevAttempt *time.Time
	prevFanout  bool
	prevSince   *time.Time
	prevTrack   *time.Time
	removedSlot *KongFPMSlot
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
	bootAt   time.Time
	// bootBaseline 是创建巡测时启动选库生效的基线，用于恢复时准确计入启动文件换库与恢复前管理换库两次迁移。
	bootBaseline KongFPMBaseline

	mu         sync.Mutex
	ready      bool
	metaLoaded bool
	pairs      map[kongFPMKey]*KongFPMPair
	slots      map[string]*KongFPMSlot
	episodes   map[string]*KongFPMEpisode
	reads      map[int64]*KongFPMRead
	// meta 记录持久化基线世代号 baseline_seq 与最近生效基线；preRecoverReloads 记恢复完成前的相对换库次数。
	meta                 KongFPMMeta
	preRecoverReloads    int64
	identities           map[int64]string
	persistedEpisodes    map[string]KongFPMEpisode
	pendingEvents        map[string][]kongFPMPendingEvent
	pendingRefresh       map[string]bool
	pendingIdentityEp    map[string]bool
	pendingInits         map[kongFPMKey]*kongFPMPendingInit
	pendingInterruptVIDs map[string]bool
	pendingBootCut       *time.Time
	// epBlocked 标记当前尚未完成对账的段（读取失败或探测核查失败），阻止该段相关的分类与状态提前落盘。
	epBlocked map[string]bool
	// epCandidates 是本轮对账算出的待提交候选段，仅在 SaveMonitorBatch 成功后晋升进 m.episodes。
	epCandidates map[string]KongFPMEpisode
	// uncertainEps 记录上一次 SaveMonitorBatch 返回错误且提交结果未知的段，下次对账先经 LoadEpisode 核实正式起点。
	uncertainEps map[string]bool
	// fanoutAt 是各模型最近一次开扩散检查的时刻（含已移出的对开的），6 小时冷却按它算。
	fanoutAt map[string]time.Time
	// removedFanout 是已移出的对开扩散的时刻：同一对重新纳入时带回去，它是冷却在库里的唯一来源。
	removedFanout map[kongFPMKey]time.Time
	scopeAt       time.Time
	dirty         kongFPMDirty

	reloadCh chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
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
	var bootBase KongFPMBaseline
	if banks != nil {
		bootBase = kongFPMCurrentBaseline(banks.Current())
	}
	return &KongFingerprintMonitor{
		cfg: cfg, banks: banks, tester: tester, accounts: accounts, quota: quota, store: store,
		now: time.Now, jitter: rand.Float64, newID: func() string { return uuid.NewString() },
		bootAt: kongNormTime(time.Now()), bootBaseline: bootBase,
		pairs: map[kongFPMKey]*KongFPMPair{}, slots: map[string]*KongFPMSlot{},
		episodes: map[string]*KongFPMEpisode{}, reads: map[int64]*KongFPMRead{}, fanoutAt: map[string]time.Time{},
		identities: map[int64]string{}, persistedEpisodes: map[string]KongFPMEpisode{},
		pendingEvents: map[string][]kongFPMPendingEvent{}, pendingRefresh: map[string]bool{},
		pendingIdentityEp: map[string]bool{}, pendingInits: map[kongFPMKey]*kongFPMPendingInit{},
		pendingInterruptVIDs: map[string]bool{},
		epBlocked:            map[string]bool{}, epCandidates: map[string]KongFPMEpisode{},
		uncertainEps: map[string]bool{}, removedFanout: map[kongFPMKey]time.Time{},
		dirty: newKongFPMDirty(), reloadCh: make(chan struct{}, 1), ctx: ctx, cancel: cancel, done: make(chan struct{}),
	}
}

// kongFPMRunning 是已启动的巡测，进程退出时由 StopKongFingerprintMonitor 停止。
var kongFPMRunning atomic.Pointer[KongFingerprintMonitor]

// Start 启动工作协程：先读回状态、补归类，再开始排程。指纹库状态里的巡测一项从此按现行库算。
func (m *KongFingerprintMonitor) Start() {
	slog.Info("kong fingerprint monitor: 启动", "models", m.cfg.Models, "interval", m.cfg.Interval.String(), "novelty", m.cfg.Novelty)
	m.banks.attach(KongFPConsumerMonitor, m.cfg.validate)
	m.banks.attachReloadHooks(m.onBankApproved, m.currentBaselineSeq)
	kongFPMRunning.Store(m)
	go m.loop()
}

func (m *KongFingerprintMonitor) currentBaselineSeq() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.metaLoaded {
		return m.meta.BaselineSeq + m.preRecoverReloads
	}
	return m.meta.BaselineSeq
}

// onBankApproved 在管理接口换库批准时在 m.mu 内原子发布新库指针并递增有效基线世代号。
// 这样新库发布与巡测对账+提交共享 m.mu 同步点，不会在候选核对与写库之间插入新库指针。
func (m *KongFingerprintMonitor) onBankApproved(bank *KongFingerprintBank, publish func(seq int64)) int64 {
	m.mu.Lock()
	active := kongFPMCurrentBaseline(bank)
	var seq int64
	if !m.metaLoaded {
		m.preRecoverReloads++
		seq = m.meta.BaselineSeq + m.preRecoverReloads
	} else {
		if m.meta.BaselineSeq == 0 || m.meta.LastActiveBaseline != active {
			m.meta.BaselineSeq++
			m.meta.LastActiveBaseline = active
			metaCopy := m.meta
			m.dirty.meta = &metaCopy
			for _, ep := range m.episodes {
				if ep.EndedAt == nil {
					m.pendingRefresh[ep.ID] = true
				}
			}
		}
		seq = m.meta.BaselineSeq
	}
	if publish != nil {
		publish(seq)
	}
	m.mu.Unlock()
	select {
	case m.reloadCh <- struct{}{}:
	default:
	}
	return seq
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
	// 退出前把已就绪的待写再写一次；使用有界独立上下文完成必要对账，但若核查/读库失败仍禁止覆盖正式历史。
	defer func() {
		m.mu.Lock()
		if m.ready {
			shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
			m.reconcileOpenEpisodesLocked(shutCtx, kongNormTime(m.now()))
			shutCancel()
			m.flushLocked()
		}
		m.mu.Unlock()
	}()
	for !m.recover() {
		if !m.sleep(kongFPMRecoverRetry) {
			return
		}
	}
	for m.ctx.Err() == nil {
		now := kongNormTime(m.now())
		if now.Sub(m.scopeAt) >= kongFPMScopeEvery {
			m.refreshScope(now)
		}
		m.mu.Lock()
		m.maintainLocked(now)
		m.reconcileOpenEpisodesLocked(m.ctx, now)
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
	case <-m.reloadCh:
		return true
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
		seeded := e.EndedAt == nil && kongFPMSeedLegacyHardCuts(&e)
		m.episodes[e.ID] = &e
		m.persistedEpisodes[e.ID] = kongFPMCloneEpisode(e)
		if seeded {
			m.dirty.episodes[e.ID] = m.episodes[e.ID]
		}
	}
	for i := range loaded.Reads {
		r := loaded.Reads[i]
		m.reads[r.AccountID] = &r
	}
	for accID, ident := range loaded.Identities {
		if ident != "" {
			m.identities[accID] = ident
		}
	}
	if loaded.Meta != nil {
		m.meta = *loaded.Meta
	}
	// 启动基线核对：先计入启动选库相对持久化基线的变化，再叠加恢复完成前发生的管理换库次数。
	bank := m.banks.Current()
	activeBaseline := kongFPMCurrentBaseline(bank)
	metaChanged := false
	if m.meta.BaselineSeq == 0 || m.meta.LastActiveBaseline != m.bootBaseline {
		m.meta.BaselineSeq++
		metaChanged = true
	}
	if m.preRecoverReloads > 0 {
		m.meta.BaselineSeq += m.preRecoverReloads
		m.preRecoverReloads = 0
		metaChanged = true
	}
	if metaChanged || m.meta.LastActiveBaseline != activeBaseline {
		m.meta.LastActiveBaseline = activeBaseline
		metaCopy := m.meta
		m.dirty.meta = &metaCopy
	}
	m.metaLoaded = true
	if m.banks != nil {
		m.banks.setSyncedSeq(m.meta.BaselineSeq)
	}
	configured := map[string]bool{}
	for _, model := range m.cfg.Models {
		configured[model] = true
	}
	// 按原测试收尾时刻升序逐个补归类并沿统一 §4.2 顺序推进子版本状态。
	sort.SliceStable(tests, func(i, j int) bool {
		a, b := tests[i].FinishedAt, tests[j].FinishedAt
		if a.IsZero() {
			a = tests[i].Facts.StartedAt
		}
		if b.IsZero() {
			b = tests[j].Facts.StartedAt
		}
		if !a.Equal(b) {
			return a.Before(b)
		}
		if !tests[i].Facts.StartedAt.Equal(tests[j].Facts.StartedAt) {
			return tests[i].Facts.StartedAt.Before(tests[j].Facts.StartedAt)
		}
		return tests[i].Facts.TestID < tests[j].Facts.TestID
	})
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
		at = kongNormTime(at)
		replayTest := kongFPMReplayTestFromFacts(st.Facts, ev, at, st.AccountID)
		m.applyLocked(due, ev, &replayTest, false, at)
		slog.Info("kong fingerprint monitor: 补归类重启前测完的测试", "account_id", st.AccountID, "model", st.Facts.Target,
			"test_id", st.Facts.TestID, "category", ev.Category)
	}
	now := kongNormTime(m.now())
	// 先结算启动时已经过期的未显示异常段，避免停机期间已到期的段在冻结前被误记晚于 EndedAt 的换库历史。
	m.expireUnverifiedEpisodesLocked(now)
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
	// 为上次进程遗留的所有未收尾巡测测试（含无平时时隙的纯 observe / fanout 测试）补齐明确中断终态；失败时记住截止线由维护重试。
	bootCut := kongFPMEarlier(m.bootAt, now)
	if err := m.store.MarkInterruptedMonitorTests(ctx, bootCut); err != nil {
		slog.Warn("kong fingerprint monitor: 启动标记未收尾巡测中断终态失败，将延后重试", "error", err)
		m.pendingBootCut = &bootCut
	}
	for key, p := range m.pairs {
		if !configured[key.Model] {
			m.removePairLocked(key, p, now)
		}
	}
	// 启动核查（§4.4）：仅对仍开放的段标记纯换库/基线核查；已关闭但仍有补归类待写事件的段会先结算早期事件再保持冻结终态。
	for _, ep := range m.episodes {
		if ep.EndedAt == nil {
			m.pendingRefresh[ep.ID] = true
		}
	}
	m.reconcileOpenEpisodesLocked(ctx, now)
	m.ready = true
	m.flushLocked()
	slog.Info("kong fingerprint monitor: 状态已读回", "pairs", len(m.pairs), "open_episodes", m.openEpisodesLocked(),
		"reclassified", len(tests), "baseline_seq", m.meta.BaselineSeq)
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
		if pi := m.pendingInits[key]; pi != nil && pi.slotID == s.ID {
			// 开测结果待核实时移出：先保存时隙引用，待核查确认是否存在后再决定是否清除临时 VID 并落盘
			m.endSlotLocked(s, "removed", now)
			pi.removedSlot = s
		} else if s.VerificationID == "" && !now.Before(s.PlannedAt.Add(m.cfg.Interval)) {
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
	if m.pendingBootCut != nil {
		cutCtx, cutCancel := context.WithTimeout(m.ctx, kongFPMPersistTimeout)
		err := m.store.MarkInterruptedMonitorTests(cutCtx, *m.pendingBootCut)
		cutCancel()
		if err == nil {
			m.pendingBootCut = nil
		}
	}
	if len(m.pendingInterruptVIDs) > 0 {
		intCtx, intCancel := context.WithTimeout(m.ctx, kongFPMPersistTimeout)
		for vid := range m.pendingInterruptVIDs {
			if intCtx.Err() != nil {
				break
			}
			if err := m.store.MarkInterruptedMonitorTest(intCtx, vid); err != nil {
				slog.Warn("kong fingerprint monitor: 重试标记单条中断测试失败，将继续保留", "verification_id", vid, "error", err)
				continue
			}
			delete(m.pendingInterruptVIDs, vid)
		}
		intCancel()
	}
	m.resolvePendingInitsLocked(now)
	for _, p := range m.pairs {
		m.maintainPairLocked(p, now)
	}
	for id, e := range m.episodes {
		if e.EndedAt != nil && now.Sub(*e.EndedAt) > kongFPMRecentEvents && m.dirty.episodes[id] == nil && len(m.pendingEvents[id]) == 0 && !m.uncertainEps[id] {
			delete(m.episodes, id)
			delete(m.persistedEpisodes, id)
			delete(m.pendingEvents, id)
			delete(m.pendingRefresh, id)
			delete(m.pendingIdentityEp, id)
			delete(m.epBlocked, id)
			delete(m.epCandidates, id)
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
		m.expireUnverifiedPairLocked(p, e, now)
	}
}

func (m *KongFingerprintMonitor) expireUnverifiedPairLocked(p *KongFPMPair, e *KongFPMEpisode, now time.Time) {
	// 结束时刻记期限（最后一次有效结果 + 24 小时），网关停着或跨测试期限时不拖到更晚时刻。
	m.closeEpisodeLocked(e, "unverified", kongFPMEarlier(now, e.LastValidAt.Add(kongFPMUnverified)))
	p.EpisodeID, p.NormalStreak, p.Tracking = "", 0, false
	if !p.FanoutPending {
		p.TrackDue = nil
	}
	m.markPair(p)
}

func (m *KongFingerprintMonitor) expireUnverifiedEpisodesLocked(now time.Time) {
	for _, p := range m.pairs {
		if e := m.episodes[p.EpisodeID]; e != nil && e.EndedAt == nil && e.ShownAt == nil && now.Sub(e.LastValidAt) >= kongFPMUnverified {
			m.expireUnverifiedPairLocked(p, e, now)
		}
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
	if m.flushBlockedLocked() {
		return nil, kongFPMIdleWake
	}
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
	// 无挑战期间观测到非空上游身份变化（U1 -> U2）即立刻原子更新 last_known_identity 并截断受影响开放段
	m.observeIdentity(account, now)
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
	m.observeIdentity(account, now)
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
	if m.flushBlockedLocked() {
		m.mu.Unlock()
		run.Abort()
		m.postpone(due, KongFPMSkipStateWriteFailed, kongFPMBusyRetry)
		return
	}
	run.SetContext(m.testContextLocked(snap, due, slot, run.Bank()))
	// 开测单一原子生效点（§4.5 约束 1）：创建 kong_fingerprint_tests 初始行与绑定时隙/消耗扩散/推进追踪在同一事务中提交。
	prevAttempt, prevFanout, prevSince, prevTrack := p.LastAttemptAt, p.FanoutPending, p.FanoutSince, p.TrackDue
	started := kongNormTime(now)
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
	initRec := run.BuildInitialRecord(started)
	if !m.flushWithInitLocked(initRec) {
		// 响应丢失（结果未知）时先核查 DB 是否已落盘，避免盲目假定未创建而重复挑战。
		checkCtx, checkCancel := context.WithTimeout(context.Background(), kongFPMPersistTimeout)
		exists, checkErr := m.store.TestExists(checkCtx, run.ID())
		checkCancel()
		switch {
		case checkErr == nil && exists:
			// 开测事务实际已落盘：标记记录中断终态（覆盖纯追踪/扩散，失败入队重试）并按中断结算该次平时时隙绑定，不重复发挑战
			markCtx, markCancel := context.WithTimeout(context.Background(), kongFPMPersistTimeout)
			m.markInterruptedVIDLocked(markCtx, run.ID())
			markCancel()
			if due.base && slot != nil && slot.EndedAt == nil {
				m.endSlotLocked(slot, "interrupted", started)
				m.newSlotLocked(p, started.Add(m.jittered()), started)
				m.markPair(p)
				m.flushLocked()
			}
			m.mu.Unlock()
			run.Abort()
			return
		case checkErr != nil:
			// 核查也失败（尚待核实）：释放执行权且不发挑战，保留前后状态待维护循环核实，禁止回退覆盖或重复开测
			slotID := ""
			if due.base && slot != nil {
				slotID = slot.ID
			}
			m.pendingInits[due.key] = &kongFPMPendingInit{
				vid: run.ID(), due: due, pair: p, slotID: slotID, started: started,
				prevAttempt: prevAttempt, prevFanout: prevFanout, prevSince: prevSince, prevTrack: prevTrack,
			}
			m.mu.Unlock()
			run.Abort()
			return
		default:
			// 明确确认未落盘：安全回退并推迟 10 分钟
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
	}
	run.MarkPreInserted(started)
	m.mu.Unlock()

	run.Execute(m.ctx, func(KongFingerprintTestEvent) {})
	sum := run.Summary()
	r := sum.Result
	if r == nil {
		return // 没走到收尾（不应发生）：重启后按库里的记录补归类
	}
	// 若有有效份在探测写库时失败或响应丢失，尝试从 DB 回读实际探测；若回读也失败则标记 probeUncertain，
	// 待维护重试核实，绝不把网络抖动误判为有效原文缺失而截断家族区间。
	replayParts := append([]KongFingerprintRunPart(nil), sum.Parts...)
	probeUncertain := false
	if sum.CompletionSummary != nil && sum.CompletionSummary.ValidPartCount > 0 {
		anyValidUnpersisted := false
		for _, rp := range replayParts {
			if rp.Valid && !rp.Persisted {
				anyValidUnpersisted = true
				break
			}
		}
		if anyValidUnpersisted {
			cctx, ccancel := context.WithTimeout(context.Background(), kongFPMPersistTimeout)
			dbProbes, cerr := m.store.ListTestProbes(cctx, sum.TestID)
			ccancel()
			if cerr != nil {
				probeUncertain = true
			} else {
				// 使用 DB 实际落盘探测替换，确保与崩溃重启路径输入完全一致
				converted := make([]KongFingerprintRunPart, 0, len(dbProbes))
				for _, dp := range dbProbes {
					converted = append(converted, KongFingerprintRunPart{
						PartIndex: dp.PartIndex, CreatedAt: kongNormTime(dp.CreatedAt), AnswerText: dp.AnswerText,
						ReportedModel: dp.ReportedModel, Valid: dp.Valid, Scores: dp.Scores, Persisted: true,
					})
				}
				replayParts = converted
			}
		}
	}
	// 停机时被取消的也在这里归类：内存里的摘要比库里全（某一份写库失败时库里少那一份），平时时隙记为"中断"。
	// 归类用这次测试的那份库：进行中换了库，这次照旧按开测时的库归类。
	due.interrupted = r.Execution == KongFingerprintExecCancelled
	bank := run.Bank()
	facts := KongFPMTestFacts{
		TestID: sum.TestID, StartedAt: kongNormTime(sum.StartedAt), Target: due.key.Model,
		FingerprintDecided: sum.FingerprintDecided, Parts: sum.Parts, Threshold: m.cfg.Novelty,
		Execution: r.Execution, Verdict: r.Verdict, EndReason: r.EndReason,
		Unreleased: bank.Unreleased(), UnreleasedFamilies: bank.UnreleasedFamiliesSummary(),
		RuleVersion: kongFingerprintRuleVersion, CompletionSummary: sum.CompletionSummary,
		LibraryDigest: bank.Digest(),
		Beta1:         bank.beta1, Tau: bank.tau,
	}
	ev := kongFPMClassify(bank, facts)
	finishAt := kongNormTime(m.now())
	if sum.FinishedRecord != nil && !sum.FinishedRecord.FinishedAt.IsZero() {
		finishAt = kongNormTime(sum.FinishedRecord.FinishedAt)
	}
	replayFacts := facts
	replayFacts.Parts = replayParts
	replayTest := kongFPMReplayTestFromFacts(replayFacts, ev, finishAt, due.key.AccountID)
	m.mu.Lock()
	if !sum.FinishPersisted && sum.FinishedRecord != nil {
		recCopy := *sum.FinishedRecord
		m.dirty.finishTests[sum.TestID] = &recCopy
	}
	m.applyLocked(due, ev, &replayTest, probeUncertain, finishAt)
	m.reconcileOpenEpisodesLocked(context.Background(), finishAt)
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

// applyLocked 按一次测试的归类推进这一对的状态（§2、§3.3）并把跨轮子版本事件按业务时序入队待对账。
func (m *KongFingerprintMonitor) applyLocked(due kongFPMDue, ev KongFPMEvidence, replay *KongFPMReplayTest, probeUncertain bool, now time.Time) {
	now = kongNormTime(now)
	ev.At = kongNormTime(ev.At)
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
		prevShownCat, prevShownSwitched := "", ""
		if e.Shown != nil {
			prevShownCat, prevShownSwitched = e.Shown.Category, e.Shown.SwitchedTo
		}
		m.updateShownLocked(e, ev)
		// D 类硬边界：确立或切换为任意非 suspect_new 显示大类（含 suspect_switch X -> Y）时，入队 category_cut，
		// 绝不删掉此前尚未完成对账的早期事件。
		if e.Shown != nil && e.Shown.Category != KongFPMCategorySuspectNew &&
			(prevShownCat == "" || prevShownCat != e.Shown.Category || prevShownSwitched != e.Shown.SwitchedTo) {
			m.pendingEvents[e.ID] = append(m.pendingEvents[e.ID], kongFPMPendingEvent{
				kind: "category_cut", at: ev.At, trigger: ev.TestID,
			})
		} else if replay != nil {
			m.enqueuePendingTestLocked(e.ID, *replay, probeUncertain, now)
		}
		p.NormalStreak, p.Tracking = 0, true
	case ev.Category == KongFPMCategoryNormal && e != nil:
		ev.EpisodeID = e.ID
		e.Tests++
		e.LastValidAt = start
		p.NormalStreak++
		if p.NormalStreak >= 2 {
			// D 类关段：先保留此前待写队列（若有）交对账结算，再冻结终态，跳过本次正常测试本身的重判
			m.closeEpisodeLocked(e, "recovered", now)
			p.EpisodeID, p.NormalStreak, p.Tracking = "", 0, false
			e = nil
		} else if replay != nil {
			m.enqueuePendingTestLocked(e.ID, *replay, probeUncertain, now)
		}
	case e != nil:
		ev.EpisodeID = e.ID
		e.Tests++
		if replay != nil {
			m.enqueuePendingTestLocked(e.ID, *replay, probeUncertain, now)
		}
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

func (m *KongFingerprintMonitor) markInterruptedVIDLocked(ctx context.Context, vid string) {
	if vid == "" {
		return
	}
	if err := m.store.MarkInterruptedMonitorTest(ctx, vid); err != nil {
		slog.Warn("kong fingerprint monitor: 标记单条中断测试终态失败，将延后重试", "verification_id", vid, "error", err)
		m.pendingInterruptVIDs[vid] = true
		return
	}
	delete(m.pendingInterruptVIDs, vid)
}

// resolvePendingInitsLocked 在维护周期内用共享预算核实先前开测事务结果未知的绑定（含核查期间被移出范围的对）。
func (m *KongFingerprintMonitor) resolvePendingInitsLocked(now time.Time) {
	if len(m.pendingInits) == 0 {
		return
	}
	budgetCtx, budgetCancel := context.WithTimeout(m.ctx, kongFPMPersistTimeout)
	defer budgetCancel()
	for key, pi := range m.pendingInits {
		if budgetCtx.Err() != nil {
			break
		}
		exists, err := m.store.TestExists(budgetCtx, pi.vid)
		if err != nil {
			continue // 仍未知，继续保留，不得按不存在回退
		}
		delete(m.pendingInits, key)
		p := m.pairs[key]
		samePair := p != nil && (pi.pair == nil || p == pi.pair)
		if exists {
			m.markInterruptedVIDLocked(budgetCtx, pi.vid)
			if pi.removedSlot != nil {
				pi.removedSlot.Outcome = "interrupted"
				m.dirty.slots[pi.removedSlot.ID] = pi.removedSlot
			} else if samePair && pi.due.base {
				if s := m.slots[pi.slotID]; s != nil && s.EndedAt == nil {
					m.endSlotLocked(s, "interrupted", now)
					m.newSlotLocked(p, pi.started.Add(m.jittered()), now)
					m.markPair(p)
				}
			}
		} else {
			if pi.removedSlot != nil {
				// 移出前未真正落盘：清除临时 VID 与开测时刻，保留 removed 终态
				pi.removedSlot.VerificationID, pi.removedSlot.StartedAt = "", nil
				if pi.removedSlot.Attempts > 0 {
					pi.removedSlot.Attempts--
				}
				m.dirty.slots[pi.removedSlot.ID] = pi.removedSlot
			} else if samePair {
				p.LastAttemptAt = pi.prevAttempt
				if pi.prevFanout && !p.FanoutPending {
					p.FanoutPending, p.FanoutSince = true, pi.prevSince
				}
				if !p.FanoutPending {
					p.TrackDue = pi.prevTrack
				}
				if pi.due.base {
					if s := m.slots[pi.slotID]; s != nil && s.EndedAt == nil {
						s.VerificationID, s.StartedAt = "", nil
						if s.Attempts > 0 {
							s.Attempts--
						}
						s.Attempts++
						s.LastSkip = KongFPMSkipStateWriteFailed
						s.DueAt = now.Add(kongFPMBusyRetry)
						m.dirty.slots[s.ID] = s
					}
				}
				if pi.due.track {
					at := now.Add(kongFPMBusyRetry)
					p.TrackDue = &at
				}
				m.markPair(p)
			}
		}
	}
}

// observeIdentity 记录账号的非空上游身份；若观测到 U1 -> U2 确定切换，按业务时序将 identity_cut 入队并立即尝试原子提交。
// 提交失败时保留待写身份与隐藏标志，绝不提前改写已持久化正式历史，也不丢弃先前的待写测试。
func (m *KongFingerprintMonitor) observeIdentity(account *Account, now time.Time) {
	ident := kongFPMIdentity(account)
	if ident == "" {
		return // 绝不被空身份覆盖
	}
	now = kongNormTime(now)
	m.mu.Lock()
	defer m.mu.Unlock()
	prev, has := m.identities[account.ID]
	if !has || prev == "" || !kongFPMIdentityHasPrefix(prev) {
		m.identities[account.ID] = ident
		m.dirty.identities[account.ID] = ident
		return
	}
	if prev == ident {
		return
	}
	m.identities[account.ID] = ident
	m.dirty.identities[account.ID] = ident
	// 先按观测时刻结算已经过期的未显示段，避免向实际已结束的段追加晚于 EndedAt 的身份硬边界。
	m.expireUnverifiedEpisodesLocked(now)
	trigger := now.UTC().Format(time.RFC3339Nano)
	for _, ep := range m.episodes {
		if ep.AccountID == account.ID && ep.EndedAt == nil {
			m.pendingEvents[ep.ID] = append(m.pendingEvents[ep.ID], kongFPMPendingEvent{
				kind: "identity_cut", at: now, trigger: trigger,
			})
			m.pendingIdentityEp[ep.ID] = true
			m.dirty.episodes[ep.ID] = ep
		}
	}
	m.reconcileOpenEpisodesLocked(m.ctx, now)
	m.flushLocked()
}

func (m *KongFingerprintMonitor) enqueuePendingTestLocked(epID string, t KongFPMReplayTest, probeUncertain bool, at time.Time) {
	tCopy := t
	q := m.pendingEvents[epID]
	for i := range q {
		if q[i].kind == "test" && q[i].test != nil && q[i].test.VerificationID == t.VerificationID {
			q[i] = kongFPMPendingEvent{kind: "test", at: at, test: &tCopy, probeUncertain: probeUncertain}
			m.pendingEvents[epID] = q
			return
		}
	}
	m.pendingEvents[epID] = append(q, kongFPMPendingEvent{kind: "test", at: at, test: &tCopy, probeUncertain: probeUncertain})
}

// reconcileOpenEpisodesLocked 按 §4.1/§4.2 单一顺序在候选副本上完成全部需要核算的段对账。
// 绝不在 SaveMonitorBatch 成功前污染已持久化正式状态；读库失败或中途换库超越时保留原状态等待重试。
func (m *KongFingerprintMonitor) reconcileOpenEpisodesLocked(readCtx context.Context, now time.Time) {
	now = kongNormTime(now)
	// 先结算此时已跨过 24 小时期限的未显示段（覆盖测试收尾、身份触发与退出对账等全部入口），防止冻结后仍产生晚于 EndedAt 的换库历史。
	m.expireUnverifiedEpisodesLocked(now)
	bank := m.banks.Current()
	if bank == nil {
		return
	}
	if readCtx == nil {
		readCtx = m.ctx
	}
	activeBaseline := kongFPMCurrentBaseline(bank)
	if m.ready && (m.meta.BaselineSeq == 0 || m.meta.LastActiveBaseline != activeBaseline) {
		m.meta.BaselineSeq++
		m.meta.LastActiveBaseline = activeBaseline
		metaCopy := m.meta
		m.dirty.meta = &metaCopy
	}
	seq := m.meta.BaselineSeq
	m.epCandidates = map[string]KongFPMEpisode{}
	m.epBlocked = map[string]bool{}

	// 整批读取共享一个受 readCtx 取消约束的总预算，避免故障时无限累积阻塞。
	budgetCtx, budgetCancel := context.WithTimeout(readCtx, 15*time.Second)
	defer budgetCancel()

	superseded := func() bool {
		return m.banks.Current() != bank || (m.ready && m.meta.BaselineSeq != seq)
	}

	for _, ep := range m.episodes {
		events := m.pendingEvents[ep.ID]
		needAlign := m.pendingRefresh[ep.ID] || m.pendingIdentityEp[ep.ID] || m.uncertainEps[ep.ID] ||
			ep.SubversionRefreshPending ||
			(ep.EndedAt == nil && ((ep.EvalBaseline != nil && !kongFPMBaselineEqual(ep.EvalBaseline, activeBaseline)) ||
				(ep.EvalBaseline == nil && (ep.FamilySpan != nil || ep.Tests > 0))))
		if !needAlign && len(events) == 0 {
			continue
		}
		if superseded() {
			m.epCandidates = map[string]KongFPMEpisode{}
			return
		}

		// 1. 若上次本段提交结果未知（含纯刷新、纯身份截断、大类截断或普通测试），回读 DB 正式段核实实际正式起点；
		// 仅更新细分正式起点，绝不覆盖内存中已推进的业务生命周期字段（如已触发的 stopped 关段）。
		if m.uncertainEps[ep.ID] {
			dbEp, err := m.store.LoadEpisode(budgetCtx, ep.ID)
			if err != nil || superseded() {
				if superseded() {
					m.epCandidates = map[string]KongFPMEpisode{}
					return
				}
				m.epBlocked[ep.ID] = true
				m.pendingRefresh[ep.ID] = true
				continue
			}
			if dbEp != nil {
				m.persistedEpisodes[ep.ID] = kongFPMCloneEpisode(*dbEp)
				// 核查待写队列中哪些事件已随该次提交落盘，跳过重复执行
				if len(events) > 0 {
					checkFailed := false
					remaining := make([]kongFPMPendingEvent, 0, len(events))
					dbCuts := map[string]bool{}
					for _, hc := range dbEp.HardCuts {
						dbCuts[hc.Kind+"|"+hc.TriggerVID+"|"+hc.At.UTC().Format(time.RFC3339Nano)] = true
					}
					for _, ev := range events {
						switch ev.kind {
						case "test":
							if ev.test != nil {
								ok, cerr := m.store.IsTestClassified(budgetCtx, ev.test.VerificationID)
								if cerr != nil {
									checkFailed = true
									break
								}
								if ok {
									continue
								}
							}
						case "identity_cut":
							if dbCuts["identity_changed||"+ev.at.UTC().Format(time.RFC3339Nano)] {
								continue
							}
						case "category_cut":
							if dbCuts["category_changed|"+ev.trigger+"|"+ev.at.UTC().Format(time.RFC3339Nano)] {
								continue
							}
						}
						if checkFailed {
							break
						}
						remaining = append(remaining, ev)
					}
					if checkFailed || superseded() {
						if superseded() {
							m.epCandidates = map[string]KongFPMEpisode{}
							return
						}
						m.epBlocked[ep.ID] = true
						m.pendingRefresh[ep.ID] = true
						continue
					}
					events = remaining
					m.pendingEvents[ep.ID] = remaining
				}
			}
		}

		// 2. 若队列中存在探测持久化状态未知的测试，回读实际落盘探测；仍失败则阻塞本段提交等待重试。
		probeErr := false
		for i := range events {
			if events[i].kind == "test" && events[i].test != nil && events[i].probeUncertain {
				dbProbes, err := m.store.ListTestProbes(budgetCtx, events[i].test.VerificationID)
				if err != nil {
					probeErr = true
					break
				}
				events[i].test.Parts = dbProbes
				events[i].probeUncertain = false
			}
		}
		if probeErr || superseded() {
			if superseded() {
				m.epCandidates = map[string]KongFPMEpisode{}
				return
			}
			m.epBlocked[ep.ID] = true
			m.pendingRefresh[ep.ID] = true
			continue
		}

		// 3. 构造独立候选副本，绝不提前改写已发布的 m.episodes[ep.ID]
		work := kongFPMCloneEpisode(*ep)
		base, hasPersisted := m.persistedEpisodes[ep.ID]
		if hasPersisted {
			work.HardCuts = append([]KongFPMHardCut(nil), base.HardCuts...)
			work.FamilySpan = kongFPMCloneFamilySpan(base.FamilySpan)
			work.Subversion = kongFPMCloneSubversion(base.Subversion)
			work.SubversionHistory = append([]KongFPMSubversionHistoryEntry(nil), base.SubversionHistory...)
			if base.EvalBaseline != nil {
				bcopy := *base.EvalBaseline
				work.EvalBaseline = &bcopy
			} else {
				work.EvalBaseline = nil
			}
			work.EvalCutoffVID = base.EvalCutoffVID
		} else {
			// 首次新段尚未正式落盘：严格以空细分状态为起点，避免未持久化的候选区间产生虚假 cleared 历史
			work.HardCuts = nil
			work.FamilySpan = nil
			work.Subversion = nil
			work.SubversionHistory = nil
			work.EvalBaseline = nil
			work.EvalCutoffVID = ""
		}

		// 3.4 若段已关闭但仍有早期未结算事件（含队首 D 类硬边界），先在临时未关闭视图上结算全部事件再恢复冻结终态
		savedEndedAt, savedEndReason := work.EndedAt, work.EndReason
		if savedEndedAt != nil && len(events) > 0 {
			work.EndedAt, work.EndReason = nil, ""
		}

		// 3.5 若队首就是非关段 D 类硬边界（identity_cut / category_cut），按 §4.2 直接截断旧区间并跳过对旧区间的过渡重判。
		evStart := 0
		leadingCut := false
		for evStart < len(events) && (events[evStart].kind == "identity_cut" || events[evStart].kind == "category_cut") {
			ev := events[evStart]
			if ev.kind == "identity_cut" {
				kongFPMCutEpisodeSpan(&work, ev.at, "identity_changed", ev.trigger, bank.Digest())
				work.EvalBaseline = &activeBaseline
			} else {
				kongFPMCutEpisodeSpan(&work, ev.at, "category_changed", ev.trigger, bank.Digest())
				work.EvalBaseline = &activeBaseline
				work.EvalCutoffVID = ev.trigger
			}
			leadingCut = true
			evStart++
		}
		tailEvents := events[evStart:]

		// 4. 若已冻结且无待写事件，或已由队首 D 类截断且无后续待写事件，无需查旧区间历史
		var persistedOnly []KongFPMReplayTest
		if work.EndedAt == nil && (!leadingCut || len(tailEvents) > 0) {
			cutAt := kongFPMEpisodeCutAt(&work)
			dbTests, err := m.store.EpisodeTests(budgetCtx, ep.ID, ep.AccountID, ep.Model, cutAt)
			if superseded() {
				m.epCandidates = map[string]KongFPMEpisode{}
				return
			}
			if err != nil {
				slog.Warn("kong fingerprint monitor: 读取段历史测试失败，阻止提前提交并延后对齐", "episode_id", ep.ID, "error", err)
				m.epBlocked[ep.ID] = true
				m.pendingRefresh[ep.ID] = true
				continue
			}

			pendingIDs := make(map[string]bool, len(tailEvents))
			for _, ev := range tailEvents {
				if ev.kind == "test" && ev.test != nil {
					pendingIDs[ev.test.VerificationID] = true
				}
			}
			persistedOnly = make([]KongFPMReplayTest, 0, len(dbTests))
			for _, dt := range dbTests {
				if !pendingIDs[dt.VerificationID] {
					persistedOnly = append(persistedOnly, dt)
				}
			}
		}

		// 阶段 1：仅在未冻结且未由队首 D 类直接截断时，以已持久化证据对齐到现行基线（或补齐 eval_cutoff_vid 落后的已落盘测试）
		alignAt := now
		if savedEndedAt != nil {
			alignAt = kongFPMEarlier(now, *savedEndedAt)
		}
		if work.EndedAt == nil && !leadingCut {
			if work.EvalBaseline == nil {
				if len(persistedOnly) > 0 || work.FamilySpan != nil {
					kongFPMAlignEpisodeBaseline(&work, bank, seq, persistedOnly, alignAt)
				} else {
					work.EvalBaseline = &activeBaseline
				}
			} else if !kongFPMBaselineEqual(work.EvalBaseline, activeBaseline) {
				kongFPMAlignEpisodeBaseline(&work, bank, seq, persistedOnly, alignAt)
			} else if len(persistedOnly) > 0 {
				orderedPersisted := kongFPMSortReplayTests(persistedOnly)
				latestPersisted := orderedPersisted[len(orderedPersisted)-1]
				if work.EvalCutoffVID != latestPersisted.VerificationID {
					cutoffIdx := -1
					if work.EvalCutoffVID != "" {
						for i, pt := range orderedPersisted {
							if pt.VerificationID == work.EvalCutoffVID {
								cutoffIdx = i
								break
							}
						}
					}
					if cutoffIdx >= 0 {
						prior := make([]KongFPMReplayTest, 0, len(orderedPersisted))
						prior = append(prior, orderedPersisted[:cutoffIdx+1]...)
						for _, pt := range orderedPersisted[cutoffIdx+1:] {
							at := pt.FinishedAt
							if at.IsZero() {
								at = pt.StartedAt
							}
							kongFPMApplyTestOnAlignedBaseline(&work, bank, prior, pt, at)
							prior = append(prior, pt)
						}
					} else if work.FamilySpan == nil {
						prior := make([]KongFPMReplayTest, 0, len(orderedPersisted))
						for _, pt := range orderedPersisted {
							if kongFPMIsHardCutExcluded(&work, pt) {
								continue
							}
							at := pt.FinishedAt
							if at.IsZero() {
								at = pt.StartedAt
							}
							kongFPMApplyTestOnAlignedBaseline(&work, bank, prior, pt, at)
							prior = append(prior, pt)
						}
					}
				}
			}
		}

		// 阶段 2：按原业务时刻顺次执行剩余待写事件（测试、身份硬边界、大类硬边界）
		prior := append([]KongFPMReplayTest(nil), persistedOnly...)
		for _, ev := range tailEvents {
			switch ev.kind {
			case "test":
				if ev.test != nil {
					kongFPMApplyTestOnAlignedBaseline(&work, bank, prior, *ev.test, ev.at)
					prior = append(prior, *ev.test)
				}
			case "identity_cut":
				kongFPMCutEpisodeSpan(&work, ev.at, "identity_changed", ev.trigger, bank.Digest())
				work.EvalBaseline = &activeBaseline
			case "category_cut":
				kongFPMCutEpisodeSpan(&work, ev.at, "category_changed", ev.trigger, bank.Digest())
				work.EvalBaseline = &activeBaseline
				work.EvalCutoffVID = ev.trigger
			}
		}
		if savedEndedAt != nil {
			work.EndedAt, work.EndReason = savedEndedAt, savedEndReason
		}
		work.SubversionPending = false
		work.SubversionRefreshPending = false
		m.epCandidates[ep.ID] = work
		m.dirty.episodes[ep.ID] = ep
	}
	if superseded() {
		m.epCandidates = map[string]KongFPMEpisode{}
	}
}

func kongFPMCloneFamilySpan(s *KongFPMFamilySpan) *KongFPMFamilySpan {
	if s == nil {
		return nil
	}
	cp := *s
	cp.LastConfirmed = kongFPMCopyLastConfirmed(s.LastConfirmed)
	return &cp
}

func kongFPMCloneSubversion(s *KongFPMSubversionSnapshot) *KongFPMSubversionSnapshot {
	if s == nil {
		return nil
	}
	cp := *s
	if s.Member != nil {
		m := *s.Member
		cp.Member = &m
	}
	if s.WindowLatestAt != nil {
		t := *s.WindowLatestAt
		cp.WindowLatestAt = &t
	}
	cp.LastConfirmed = kongFPMCopyLastConfirmed(s.LastConfirmed)
	if len(s.Support) > 0 {
		cp.Support = make(map[string]float64, len(s.Support))
		for k, v := range s.Support {
			cp.Support[k] = v
		}
	}
	return &cp
}

func kongFPMCloneEpisode(e KongFPMEpisode) KongFPMEpisode {
	cp := e
	cp.HardCuts = append([]KongFPMHardCut(nil), e.HardCuts...)
	cp.FamilySpan = kongFPMCloneFamilySpan(e.FamilySpan)
	cp.Subversion = kongFPMCloneSubversion(e.Subversion)
	cp.SubversionHistory = append([]KongFPMSubversionHistoryEntry{}, e.SubversionHistory...)
	if e.EvalBaseline != nil {
		b := *e.EvalBaseline
		cp.EvalBaseline = &b
	}
	return cp
}

// flushBlockedLocked 判断当前是否存在未核实开测、读库阻塞段、或尚未产出已核实候选的待对账/提交未知段。
// 巡测保持单一原子事务提交契约：存在任一未就绪依赖时整批暂缓提交，杜绝跨实体（扩散、身份、移出、核查）事务拆分。
func (m *KongFingerprintMonitor) flushBlockedLocked() bool {
	if len(m.pendingInits) > 0 || len(m.epBlocked) > 0 {
		return true
	}
	for epID := range m.uncertainEps {
		if _, hasCand := m.epCandidates[epID]; !hasCand {
			return true
		}
	}
	for epID, evs := range m.pendingEvents {
		if len(evs) > 0 {
			if _, hasCand := m.epCandidates[epID]; !hasCand {
				return true
			}
		}
	}
	for epID := range m.dirty.episodes {
		if m.pendingRefresh[epID] || m.pendingIdentityEp[epID] {
			if _, hasCand := m.epCandidates[epID]; !hasCand {
				return true
			}
		}
	}
	return false
}

// flushLocked 把待写的各行按此刻的最新状态在一个事务里写库；写不成就留着，下次连同新的变化一起重写。返回是否都已写进库。
func (m *KongFingerprintMonitor) flushLocked() bool {
	return m.flushWithInitLocked(nil)
}

func (m *KongFingerprintMonitor) flushWithInitLocked(initTest *KongFingerprintTestRecord) bool {
	if m.dirty.empty() && initTest == nil {
		return true
	}
	if m.flushBlockedLocked() {
		return false
	}

	b := &KongFPMBatch{
		Pairs:           make([]KongFPMPair, 0, len(m.dirty.pairs)),
		Slots:           make([]KongFPMSlot, 0, len(m.dirty.slots)),
		Episodes:        make([]KongFPMEpisode, 0, len(m.dirty.episodes)),
		Reads:           make([]KongFPMRead, 0, len(m.dirty.reads)),
		Classifications: make(map[string]KongFPMEvidence, len(m.dirty.cls)),
		Identities:      make(map[int64]string, len(m.dirty.identities)),
		InitTest:        initTest,
		FinishTests:     make([]*KongFingerprintTestRecord, 0, len(m.dirty.finishTests)),
	}
	for _, p := range m.dirty.pairs {
		b.Pairs = append(b.Pairs, *p)
	}
	for _, s := range m.dirty.slots {
		b.Slots = append(b.Slots, *s)
	}
	flushedEpisodes := make([]string, 0, len(m.dirty.episodes))
	for id, e := range m.dirty.episodes {
		if cand, ok := m.epCandidates[id]; ok {
			b.Episodes = append(b.Episodes, kongFPMCloneEpisode(cand))
		} else {
			b.Episodes = append(b.Episodes, kongFPMCloneEpisode(*e))
		}
		flushedEpisodes = append(flushedEpisodes, id)
	}
	for _, r := range m.dirty.reads {
		b.Reads = append(b.Reads, *r)
	}
	for id, ev := range m.dirty.cls {
		b.Classifications[id] = ev
	}
	flushedMeta := false
	if m.dirty.meta != nil && m.metaLoaded {
		mc := *m.dirty.meta
		b.Meta = &mc
		flushedMeta = true
	}
	for accID, ident := range m.dirty.identities {
		b.Identities[accID] = ident
	}
	for _, rec := range m.dirty.finishTests {
		if rec != nil {
			rc := *rec
			b.FinishTests = append(b.FinishTests, &rc)
		}
	}
	if len(b.Pairs)+len(b.Slots)+len(b.Episodes)+len(b.Reads)+len(b.Classifications)+len(b.Identities)+len(b.FinishTests) == 0 &&
		b.Meta == nil && b.InitTest == nil {
		return true
	}

	ctx, cancel := context.WithTimeout(context.Background(), kongFPMPersistTimeout)
	defer cancel()
	if err := m.store.SaveMonitorBatch(ctx, b); err != nil {
		slog.Warn("kong fingerprint monitor: 写巡测状态失败，保留已持久化正式状态并稍后重试", "error", err,
			"pairs", len(b.Pairs), "slots", len(b.Slots), "episodes", len(b.Episodes))
		for _, epID := range flushedEpisodes {
			m.uncertainEps[epID] = true
			if _, hasCand := m.epCandidates[epID]; hasCand {
				m.pendingRefresh[epID] = true
			}
		}
		m.epCandidates = map[string]KongFPMEpisode{}
		return false
	}
	// 持久化成功：将候选正式晋升进 m.episodes 与 m.persistedEpisodes，整体清空 dirty 并清除对应待写标记与队列
	for _, epID := range flushedEpisodes {
		if cand, ok := m.epCandidates[epID]; ok {
			if ep := m.episodes[epID]; ep != nil {
				*ep = kongFPMCloneEpisode(cand)
			}
			m.persistedEpisodes[epID] = kongFPMCloneEpisode(cand)
		} else if ep := m.episodes[epID]; ep != nil {
			m.persistedEpisodes[epID] = kongFPMCloneEpisode(*ep)
		}
		delete(m.pendingEvents, epID)
		delete(m.pendingRefresh, epID)
		delete(m.pendingIdentityEp, epID)
		delete(m.uncertainEps, epID)
	}
	savedMeta := m.dirty.meta
	m.dirty = newKongFPMDirty()
	if !flushedMeta {
		m.dirty.meta = savedMeta
	}
	m.epCandidates = map[string]KongFPMEpisode{}
	return true
}

// Status 是状态接口的内容（读内存）；指纹库一块由 handler 补上。
func (m *KongFingerprintMonitor) Status() KongFPMStatus {
	var bank *KongFingerprintBank
	if m != nil && m.banks != nil {
		bank = m.banks.Current()
	}
	return m.StatusForBank(bank)
}

// StatusForBank 按调用方固定的现行库快照生成巡测状态，保证 /monitor 响应内全部段与 library 块同属同一基线。
func (m *KongFingerprintMonitor) StatusForBank(activeBank *KongFingerprintBank) KongFPMStatus {
	st, _ := m.StatusForBankWithSeq(activeBank, 0)
	return st
}

// StatusForBankWithSeq 在校验世代号未落后于巡测已生效世代的前提下返回巡测状态；若巡测已推进到更新世代则返回 aligned=false 供调用方重试快照。
func (m *KongFingerprintMonitor) StatusForBankWithSeq(activeBank *KongFingerprintBank, expectedSeq int64) (KongFPMStatus, bool) {
	if m == nil {
		return KongFPMStatus{GeneratedAt: time.Now().UTC(), Accounts: []KongFPMAccountStatus{}, Recent: []KongFPMEvent{}}, true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if expectedSeq > 0 && m.metaLoaded && m.meta.BaselineSeq > expectedSeq {
		return KongFPMStatus{}, false
	}
	if activeBank == nil && m.banks != nil {
		activeBank = m.banks.Current()
	}
	activeBaseline := kongFPMCurrentBaseline(activeBank)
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
			ep := kongFPMCloneEpisode(*e)
			// 细分正式历史与书签严格取自已持久化正式状态，避免未落库变更提前对外泄露
			if persisted, ok := m.persistedEpisodes[e.ID]; ok {
				ep.FamilySpan = kongFPMCloneFamilySpan(persisted.FamilySpan)
				ep.Subversion = kongFPMCloneSubversion(persisted.Subversion)
				ep.SubversionHistory = append([]KongFPMSubversionHistoryEntry{}, persisted.SubversionHistory...)
				if persisted.EvalBaseline != nil {
					bc := *persisted.EvalBaseline
					ep.EvalBaseline = &bc
				} else {
					ep.EvalBaseline = nil
				}
			} else {
				ep.FamilySpan = nil
				ep.Subversion = nil
				ep.SubversionHistory = []KongFPMSubversionHistoryEntry{}
				ep.EvalBaseline = nil
			}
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
			// 读路径守卫与页面展示门控（§3.2、§4.3）：任何待写/待刷新/身份待落盘/基线未对齐期间隐藏活动 subversion 与活动 family_span 并置 pending=true
			refreshPending := m.pendingRefresh[e.ID] || m.epBlocked[e.ID] || m.uncertainEps[e.ID] || ep.SubversionRefreshPending
			unaligned := refreshPending || m.pendingIdentityEp[e.ID] || len(m.pendingEvents[e.ID]) > 0 ||
				ep.SubversionPending ||
				(ep.EvalBaseline != nil && !kongFPMBaselineEqual(ep.EvalBaseline, activeBaseline))
			ep.SubversionRefreshPending = refreshPending
			if unaligned {
				ep.Subversion = nil
				ep.FamilySpan = nil
				ep.SubversionPending = true
			} else if ps.State != "shown" || ep.Shown == nil || ep.Shown.Category != KongFPMCategorySuspectNew ||
				ep.FamilySpan == nil || activeBank == nil {
				ep.Subversion = nil
				ep.SubversionPending = false
			} else if _, hasFam := activeBank.UnreleasedFamily(ep.FamilySpan.Family); !hasFam {
				ep.Subversion = nil
				ep.SubversionPending = false
			} else {
				ep.SubversionPending = false
			}
			ps.Episode = &ep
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
	return st, true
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
		// 细分切换事件严格取自已持久化正式历史，避免未落库切换提前对外发布
		if persisted, ok := m.persistedEpisodes[e.ID]; ok {
			for _, sh := range persisted.SubversionHistory {
				if sh.Kind != "observed_switch" || !within(sh.At) {
					continue
				}
				ev := base
				ev.Kind, ev.At = "subversion_switch", sh.At
				ev.Subversion = &KongFPMSubversionSwitchEvent{
					Family:     sh.Family,
					From:       sh.From,
					To:         sh.To,
					BankDigest: sh.BankDigest,
				}
				out = append(out, ev)
			}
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
