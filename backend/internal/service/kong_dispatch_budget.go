package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

// 其他用途共用的放行额度（工作区 DESIGN-work-reserve.md 第 3.1 节）。
//
// 主会话在系统外定期评估、整体替换一份设置：状态（allow 放行 / pause 暂停 / off 关闭）、美元额度、起算时刻、预计下次评估
// 时刻、评估时刻与豁免的 key。网关从起算时刻起累计不在豁免名单上的 key 的计费金额（标价 total_cost，一个共用的计数），
// 暂停或累计已达额度时拒绝它们的新请求（计费资格检查的第一步）与长连接里新的一轮。额度不会自己补充，只有主会话重新设置才变。
// 没有设置（或 off）时不生效。拒绝按 Codex 认得的“用量已用完”回包，恢复时刻取预计下次评估时刻（已过去时取此刻加 30 分钟）。
//
// 设置与累计放在同一个原子快照里，判限与读回用的总是同一份。发布只在一把短锁里比较、替换快照；累计查询在另一把锁里串行、
// 不挡发布，写回前确认设置还是查询时那一份，换过了就丢掉。设置只往新的方向换：评估时刻更新的，或同一评估时刻从放行改成
// 暂停；迟到的旧设置与读到的空结果不覆盖已有的设置（关闭用 off 表达）。
//
// 累计不精确到单个请求：后台每 20 秒增量累加新的用量行、每 5 分钟整段重算一次（补上并发提交时编号后到先写的行），所以会多放出
// 最多二十秒左右的用量；每次先增量、再到点整段重算（整段失败照常用增量，过 5 分钟再试）；同一份设置下累计只增不减（整段结果
// 小于已有累计时保留已有累计，用量明细被清理也不回落；进程重启后按剩下的明细重算）。累计还没算出来时（刚启动、刚换了起算时刻
// 或豁免名单）按没用算，额度为 0 的放行一律拒绝。金额按百万分之一美元取整后比较。

const (
	KongDispatchStateAllow = "allow"
	KongDispatchStatePause = "pause"
	KongDispatchStateOff   = "off"

	kongDispatchRefreshEvery  = 20 * time.Second
	kongDispatchRecountEvery  = 5 * time.Minute
	kongDispatchResetFallback = 30 * time.Minute
	kongDispatchQueryTimeout  = 10 * time.Second
	kongDispatchMaxBudgetUSD  = 1e9
)

var (
	ErrKongDispatchExhausted = infraerrors.TooManyRequests("KONG_DISPATCH_BUDGET_EXHAUSTED", "other-use dispatch budget is used up; waiting for the next evaluation")
	ErrKongDispatchPaused    = infraerrors.TooManyRequests("KONG_DISPATCH_PAUSED", "other-use dispatch is paused; waiting for the next evaluation")

	ErrKongDispatchStale = errors.New("evaluated_at is not newer than the current setting")
)

// KongDispatchBudgetSetting 是一份设置。时刻都是 UTC、精确到微秒，金额精确到 6 位小数（与库里一致），ExemptKeyIDs 升序、不重复。
type KongDispatchBudgetSetting struct {
	State        string    `json:"state"`
	BudgetUSD    float64   `json:"budget_usd"`
	StartAt      time.Time `json:"start_at"`
	NextEvalAt   time.Time `json:"next_eval_at"`
	EvaluatedAt  time.Time `json:"evaluated_at"`
	ExemptKeyIDs []int64   `json:"exempt_key_ids"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func (s KongDispatchBudgetSetting) sameContent(o KongDispatchBudgetSetting) bool {
	return s.State == o.State && s.BudgetUSD == o.BudgetUSD && s.StartAt.Equal(o.StartAt) && s.NextEvalAt.Equal(o.NextEvalAt) &&
		s.EvaluatedAt.Equal(o.EvaluatedAt) && slices.Equal(s.ExemptKeyIDs, o.ExemptKeyIDs)
}

// kongDispatchSupersedes 报告 s 能不能换掉 cur：评估时刻更新，或同一评估时刻从放行改成暂停。
func kongDispatchSupersedes(s, cur KongDispatchBudgetSetting) bool {
	return s.EvaluatedAt.After(cur.EvaluatedAt) ||
		(s.EvaluatedAt.Equal(cur.EvaluatedAt) && cur.State == KongDispatchStateAllow && s.State == KongDispatchStatePause)
}

// KongDispatchBudgetRepository 是放行额度的存储与用量累计。
type KongDispatchBudgetRepository interface {
	// GetKongDispatchBudget 返回当前的设置，没有时为 nil。
	GetKongDispatchBudget(ctx context.Context) (*KongDispatchBudgetSetting, error)
	// PutKongDispatchBudget 在能换掉当前设置时写入（kongDispatchSupersedes 同一规则），返回是否写了与写后（或未写时）当前的设置。
	PutKongDispatchBudget(ctx context.Context, s KongDispatchBudgetSetting) (bool, *KongDispatchBudgetSetting, error)
	// SumKongDispatchSpend 累计 start 之后、编号大于 afterID、不在 exempt 里的 key 的用量行标价金额，返回金额与见到的最大编号。
	SumKongDispatchSpend(ctx context.Context, start time.Time, exempt []int64, afterID int64) (float64, int64, error)
}

type kongDispatchSpent struct {
	usd     float64
	lastID  int64
	asOf    time.Time
	fullAt  time.Time // 上一次整段重算成功的时刻
	fullTry time.Time // 上一次尝试整段重算的时刻
}

// kongDispatchState 是一份设置与它的累计（累计只属于这份设置的起算时刻与豁免名单；还没算出来时为 nil）。
type kongDispatchState struct {
	setting *KongDispatchBudgetSetting
	spent   *kongDispatchSpent
}

// KongDispatchBudget 持有当前设置与累计。
type KongDispatchBudget struct {
	repo  KongDispatchBudgetRepository
	now   func() time.Time
	state atomic.Pointer[kongDispatchState]

	mu        sync.Mutex // 发布与写回累计时比较、替换快照
	refreshMu sync.Mutex // 串行累计查询
	stopOnce  sync.Once
	stop      chan struct{}
	done      chan struct{}
}

var kongDispatchBudgetRT atomic.Pointer[KongDispatchBudget]

// NewKongDispatchBudget 创建放行额度组件；Start 之后检查才生效。
func NewKongDispatchBudget(repo KongDispatchBudgetRepository) *KongDispatchBudget {
	return &KongDispatchBudget{repo: repo, now: time.Now, stop: make(chan struct{}), done: make(chan struct{})}
}

// Start 读入设置（失败时重试几次）、算一次累计，然后在后台定期刷新，并让计费资格检查开始用它。
func (b *KongDispatchBudget) Start(ctx context.Context) {
	if b == nil || b.repo == nil {
		return
	}
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Second)
		}
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		s, err := b.repo.GetKongDispatchBudget(rctx)
		cancel()
		if err == nil {
			b.publish(s)
			break
		}
		slog.Error("kong dispatch budget: 读设置失败", "attempt", attempt+1, "error", err)
	}
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	b.refresh(rctx)
	cancel()
	kongDispatchBudgetRT.Store(b)
	go b.loop()
}

// StopRefresh 仅停止并等待后台刷新协程退出，保留最后生效的快照继续拦截停机期间仍在途的请求/WS 帧。
func (b *KongDispatchBudget) StopRefresh() {
	if b == nil {
		return
	}
	b.stopOnce.Do(func() {
		close(b.stop)
		<-b.done
	})
}

// Stop 停止后台刷新并注销全局实例（测试清理用）。
func (b *KongDispatchBudget) Stop() {
	if b == nil {
		return
	}
	kongDispatchBudgetRT.CompareAndSwap(b, nil)
	b.StopRefresh()
}

// StopKongDispatchBudget 停止正在生效的放行额度后台刷新（进程退出时用，保留末次快照直至进程结束）。
func StopKongDispatchBudget() {
	if b := kongDispatchBudgetRT.Load(); b != nil {
		b.StopRefresh()
	}
}

func (b *KongDispatchBudget) loop() {
	defer close(b.done)
	t := time.NewTicker(kongDispatchRefreshEvery)
	defer t.Stop()
	for {
		select {
		case <-b.stop:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			if s, err := b.repo.GetKongDispatchBudget(ctx); err != nil {
				slog.Warn("kong dispatch budget: 读设置失败，沿用当前的", "error", err)
			} else {
				b.publish(s)
			}
			b.refresh(ctx)
			cancel()
		}
	}
}

// publish 把读到或写入的设置换成当前的：只往新的方向换（kongDispatchSupersedes），空结果不清掉已有的设置。起算时刻与豁免名单
// 没变时沿用累计。返回此刻当前的设置。
func (b *KongDispatchBudget) publish(s *KongDispatchBudgetSetting) *KongDispatchBudgetSetting {
	b.mu.Lock()
	defer b.mu.Unlock()
	cur := b.state.Load()
	if s == nil {
		if cur == nil {
			return nil
		}
		return cur.setting
	}
	if cur != nil && cur.setting != nil && !kongDispatchSupersedes(*s, *cur.setting) {
		return cur.setting
	}
	cp := *s
	next := &kongDispatchState{setting: &cp}
	if cur != nil && cur.setting != nil && cur.spent != nil && cur.setting.StartAt.Equal(s.StartAt) &&
		slices.Equal(cur.setting.ExemptKeyIDs, s.ExemptKeyIDs) {
		next.spent = cur.spent
	}
	b.state.Store(next)
	return &cp
}

// refresh 按当前设置更新累计：已有累计时先加新的用量行，到了整段重算的时候再从头算一遍，取两者中大的（同一份设置下只增不减，
// 明细被清理也不回落）；还没有累计时直接整段算。每次查询单独限时。写回时设置已经换过就丢掉这次的结果。
func (b *KongDispatchBudget) refresh(ctx context.Context) {
	b.refreshMu.Lock()
	defer b.refreshMu.Unlock()
	cur := b.state.Load()
	if cur == nil || cur.setting == nil || cur.setting.State == KongDispatchStateOff {
		return
	}
	s, prev, now := cur.setting, cur.spent, b.now()
	sum := func(afterID int64) (float64, int64, error) {
		qctx, cancel := context.WithTimeout(ctx, kongDispatchQueryTimeout)
		defer cancel()
		return b.repo.SumKongDispatchSpend(qctx, s.StartAt, s.ExemptKeyIDs, afterID)
	}
	var next *kongDispatchSpent
	if prev != nil {
		n := *prev
		if usd, maxID, err := sum(prev.lastID); err != nil {
			slog.Warn("kong dispatch budget: 增量累计失败，沿用上次的值", "error", err)
		} else {
			n.usd += usd
			n.asOf = now
			if maxID > n.lastID {
				n.lastID = maxID
			}
		}
		next = &n
	}
	if next == nil || now.Sub(next.fullTry) >= kongDispatchRecountEvery {
		usd, maxID, err := sum(0)
		switch {
		case err == nil && next == nil:
			next = &kongDispatchSpent{usd: usd, lastID: maxID, asOf: now, fullAt: now, fullTry: now}
		case err == nil:
			if usd > next.usd {
				next.usd = usd
			}
			if maxID > next.lastID {
				next.lastID = maxID
			}
			next.asOf, next.fullAt, next.fullTry = now, now, now
		default:
			slog.Warn("kong dispatch budget: 整段累计失败", "error", err)
			if next != nil {
				next.fullTry = now
			}
		}
	}
	if next == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if latest := b.state.Load(); latest == nil || latest.setting != s {
		return
	}
	b.state.Store(&kongDispatchState{setting: s, spent: next})
}

// Put 整体替换设置：能换掉当前设置时写入；与当前完全相同时按已写入返回（重复设置结果相同）；否则返回 ErrKongDispatchStale 与
// 当前的设置（库里读到的更新的设置同时换成当前的）。写入后马上算一次累计（不挡判限：暂停不需要累计就生效）。
func (b *KongDispatchBudget) Put(ctx context.Context, s KongDispatchBudgetSetting) (*KongDispatchBudgetSetting, error) {
	applied, current, err := b.repo.PutKongDispatchBudget(ctx, s)
	if err != nil {
		return nil, err
	}
	cur := b.publish(current)
	if !applied {
		if current != nil && current.sameContent(s) {
			return cur, nil
		}
		return cur, ErrKongDispatchStale
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*kongDispatchQueryTimeout)
	defer cancel()
	b.refresh(rctx)
	return cur, nil
}

// KongDispatchBudgetView 是管理接口读回的内容。
type KongDispatchBudgetView struct {
	Configured   bool                       `json:"configured"`
	Setting      *KongDispatchBudgetSetting `json:"setting"`
	SpentUSD     *float64                   `json:"spent_usd"`
	RemainingUSD *float64                   `json:"remaining_usd"`
	SpentAsOf    *time.Time                 `json:"spent_as_of"`
	ResetsAt     *time.Time                 `json:"resets_at"`
	Blocking     bool                       `json:"blocking"`
}

// View 返回当前设置、累计与此刻是否在拒绝受约束的 key（同一份快照）。
func (b *KongDispatchBudget) View() KongDispatchBudgetView {
	var v KongDispatchBudgetView
	if b == nil {
		return v
	}
	st := b.state.Load()
	if st == nil || st.setting == nil {
		return v
	}
	now := b.now()
	cp := *st.setting
	v.Configured, v.Setting = true, &cp
	if sp := st.spent; sp != nil {
		used, left, at := sp.usd, cp.BudgetUSD-sp.usd, sp.asOf.UTC()
		if left < 0 {
			left = 0
		}
		v.SpentUSD, v.RemainingUSD, v.SpentAsOf = &used, &left, &at
	}
	if cp.State != KongDispatchStateOff {
		r := kongDispatchResetsAt(&cp, now).UTC()
		v.ResetsAt = &r
	}
	v.Blocking = kongDispatchBlockErr(st, now) != nil
	return v
}

// kongDispatchResetsAt 是拒绝时给的恢复时刻：预计下次评估（往后取整到秒，回包按秒写不会变早）；它已过去或不到一秒时取此刻加
// 30 分钟（同样取整到秒）。
func kongDispatchResetsAt(s *KongDispatchBudgetSetting, now time.Time) time.Time {
	at := s.NextEvalAt
	if !at.After(now.Add(time.Second)) {
		at = now.Add(kongDispatchResetFallback)
	}
	if r := at.Truncate(time.Second); !r.Equal(at) {
		return r.Add(time.Second)
	}
	return at
}

// kongDispatchMicros 把美元取整到百万分之一（与库里额度的精度一致），比较时不受浮点累加误差影响。
func kongDispatchMicros(usd float64) int64 {
	return int64(math.Round(usd * 1e6))
}

func kongDispatchBlockErr(st *kongDispatchState, now time.Time) error {
	s := st.setting
	switch s.State {
	case KongDispatchStatePause:
		return withWindowResetsMetadata(ErrKongDispatchPaused, kongDispatchResetsAt(s, now))
	case KongDispatchStateAllow:
		if s.BudgetUSD <= 0 || (st.spent != nil && kongDispatchMicros(st.spent.usd) >= kongDispatchMicros(s.BudgetUSD)) {
			return withWindowResetsMetadata(ErrKongDispatchExhausted, kongDispatchResetsAt(s, now))
		}
	}
	return nil
}

// kongDispatchActive 返回生效中的快照：没有组件、没有设置或关闭时为 nil。
func kongDispatchActive() (*KongDispatchBudget, *kongDispatchState) {
	b := kongDispatchBudgetRT.Load()
	if b == nil {
		return nil, nil
	}
	st := b.state.Load()
	if st == nil || st.setting == nil || st.setting.State == KongDispatchStateOff {
		return b, nil
	}
	return b, st
}

// KongDispatchExempt 报告 key 是否不受放行额度约束（在豁免名单上，或没有生效的设置）。
func KongDispatchExempt(apiKeyID int64) bool {
	_, st := kongDispatchActive()
	if st == nil {
		return true
	}
	_, found := slices.BinarySearch(st.setting.ExemptKeyIDs, apiKeyID)
	return found
}

// KongDispatchBudgetErr 是放行额度的检查：key 受约束、而此刻暂停或额度已用完时返回拒绝的错误，否则 nil。
func KongDispatchBudgetErr(apiKey *APIKey) error {
	b, st := kongDispatchActive()
	if st == nil || apiKey == nil {
		return nil
	}
	if _, found := slices.BinarySearch(st.setting.ExemptKeyIDs, apiKey.ID); found {
		return nil
	}
	return kongDispatchBlockErr(st, b.now())
}

// KongCurrentDispatchBudget 返回正在生效的放行额度组件（管理接口用），没有时为 nil。
func KongCurrentDispatchBudget() *KongDispatchBudget {
	return kongDispatchBudgetRT.Load()
}

// NormalizeKongDispatchBudgetSetting 校验并规整一份要写入的设置：金额取到 6 位小数、时刻取到微秒（与库里一致，重发才比得上）。
func NormalizeKongDispatchBudgetSetting(s KongDispatchBudgetSetting) (KongDispatchBudgetSetting, error) {
	switch s.State {
	case KongDispatchStateAllow, KongDispatchStatePause, KongDispatchStateOff:
	default:
		return s, fmt.Errorf("state 只能是 allow / pause / off")
	}
	if math.IsNaN(s.BudgetUSD) || s.BudgetUSD < 0 || s.BudgetUSD > kongDispatchMaxBudgetUSD {
		return s, fmt.Errorf("budget_usd 要在 0 到 %g 之间", kongDispatchMaxBudgetUSD)
	}
	s.BudgetUSD, _ = strconv.ParseFloat(strconv.FormatFloat(s.BudgetUSD, 'f', 6, 64), 64)
	if s.StartAt.IsZero() || s.NextEvalAt.IsZero() || s.EvaluatedAt.IsZero() {
		return s, fmt.Errorf("start_at、next_eval_at、evaluated_at 都必填")
	}
	s.StartAt = s.StartAt.UTC().Truncate(time.Microsecond)
	s.NextEvalAt = s.NextEvalAt.UTC().Truncate(time.Microsecond)
	s.EvaluatedAt = s.EvaluatedAt.UTC().Truncate(time.Microsecond)
	if !s.NextEvalAt.After(s.EvaluatedAt) {
		return s, fmt.Errorf("next_eval_at 要晚于 evaluated_at")
	}
	ids := slices.Clone(s.ExemptKeyIDs)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	for _, id := range ids {
		if id < 1 {
			return s, fmt.Errorf("exempt_key_ids 必须是正整数")
		}
	}
	if ids == nil {
		ids = []int64{}
	}
	s.ExemptKeyIDs = ids
	s.UpdatedAt = time.Time{}
	return s, nil
}
