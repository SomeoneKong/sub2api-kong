//go:build unit

package service

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// kongDispatchFakeRepo 按“用量行”算累计：每行 {id, key, at, usd}；Put 的裁决同数据库那条条件写入。
type kongDispatchFakeRepo struct {
	setting *KongDispatchBudgetSetting
	rows    []kongDispatchFakeRow
	sums    int
	fulls   int
	sumErr  error
	fullErr error         // 只让整段累计失败
	block   chan struct{} // 非空时累计查询先等它关闭
}

type kongDispatchFakeRow struct {
	id  int64
	key int64
	at  time.Time
	usd float64
}

func (r *kongDispatchFakeRepo) GetKongDispatchBudget(context.Context) (*KongDispatchBudgetSetting, error) {
	if r.setting == nil {
		return nil, nil
	}
	cp := *r.setting
	return &cp, nil
}

func (r *kongDispatchFakeRepo) PutKongDispatchBudget(_ context.Context, s KongDispatchBudgetSetting) (bool, *KongDispatchBudgetSetting, error) {
	if r.setting != nil && !kongDispatchSupersedes(s, *r.setting) {
		cp := *r.setting
		return false, &cp, nil
	}
	cp := s
	r.setting = &cp
	out := s
	return true, &out, nil
}

func (r *kongDispatchFakeRepo) SumKongDispatchSpend(_ context.Context, start time.Time, exempt []int64, afterID int64) (float64, int64, error) {
	if r.block != nil {
		<-r.block
	}
	if r.sumErr != nil {
		return 0, 0, r.sumErr
	}
	r.sums++
	if afterID == 0 {
		if r.fullErr != nil {
			return 0, 0, r.fullErr
		}
		r.fulls++
	}
	usd, maxID := 0.0, afterID
	for _, row := range r.rows {
		if row.id <= afterID || row.at.Before(start) || slices.Contains(exempt, row.key) {
			continue
		}
		usd += row.usd
		if row.id > maxID {
			maxID = row.id
		}
	}
	return usd, maxID, nil
}

func newKongDispatchHarness(t *testing.T) (*KongDispatchBudget, *kongDispatchFakeRepo, *time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	repo := &kongDispatchFakeRepo{}
	b := NewKongDispatchBudget(repo)
	b.now = func() time.Time { return now }
	kongDispatchBudgetRT.Store(b)
	t.Cleanup(func() { kongDispatchBudgetRT.Store(nil) })
	return b, repo, &now
}

func kongDispatchSetting(state string, usd float64, start, evaluated time.Time, exempt ...int64) KongDispatchBudgetSetting {
	s, err := NormalizeKongDispatchBudgetSetting(KongDispatchBudgetSetting{State: state, BudgetUSD: usd, StartAt: start,
		NextEvalAt: evaluated.Add(12 * time.Hour), EvaluatedAt: evaluated, ExemptKeyIDs: exempt})
	if err != nil {
		panic(err)
	}
	return s
}

func TestKongDispatchBudget_NoSettingAllowsEverything(t *testing.T) {
	newKongDispatchHarness(t)
	require.NoError(t, KongDispatchBudgetErr(&APIKey{ID: 7}))
	require.True(t, KongDispatchExempt(7))
	kongDispatchBudgetRT.Store(nil)
	require.NoError(t, KongDispatchBudgetErr(&APIKey{ID: 7}), "组件没启动时不生效")
}

func TestKongDispatchBudget_ExhaustedPausedExemptOff(t *testing.T) {
	b, repo, now := newKongDispatchHarness(t)
	ctx := context.Background()
	start := now.Add(-time.Hour)
	repo.rows = []kongDispatchFakeRow{
		{id: 1, key: 7, at: start.Add(-time.Minute), usd: 500}, // 起算之前的不算
		{id: 2, key: 7, at: start.Add(time.Minute), usd: 60},
		{id: 3, key: 9, at: start.Add(2 * time.Minute), usd: 1000}, // 豁免的 key 不算
	}
	_, err := b.Put(ctx, kongDispatchSetting(KongDispatchStateAllow, 100, start, *now, 9))
	require.NoError(t, err)
	v := b.View()
	require.InDelta(t, 60, *v.SpentUSD, 1e-9)
	require.InDelta(t, 40, *v.RemainingUSD, 1e-9)
	require.False(t, v.Blocking)
	require.NoError(t, KongDispatchBudgetErr(&APIKey{ID: 7}))
	require.False(t, KongDispatchExempt(7))
	require.True(t, KongDispatchExempt(9))

	repo.rows = append(repo.rows, kongDispatchFakeRow{id: 4, key: 8, at: now.Add(-time.Minute), usd: 45})
	b.refresh(ctx)
	require.Equal(t, 1, repo.fulls, "之后只加新的用量行")
	require.True(t, b.View().Blocking)
	err = KongDispatchBudgetErr(&APIKey{ID: 7})
	require.ErrorIs(t, err, ErrKongDispatchExhausted)
	require.NoError(t, KongDispatchBudgetErr(&APIKey{ID: 9}), "豁免的 key 不受约束")

	ul, ok := KongUsageLimitFromError(err, *now)
	require.True(t, ok, "放行额度用完按用量已用完回")
	require.True(t, ul.ResetsAt.Equal(now.Add(12*time.Hour)), "恢复时刻是预计下次评估")
	require.Zero(t, ul.WindowMinutes)

	// 预计下次评估已经过去：恢复时刻取此刻加 30 分钟
	*now = now.Add(13 * time.Hour)
	ul, _ = KongUsageLimitFromError(KongDispatchBudgetErr(&APIKey{ID: 7}), *now)
	require.True(t, ul.ResetsAt.Equal(now.Add(30*time.Minute)))

	// 暂停：不论剩多少
	_, err = b.Put(ctx, kongDispatchSetting(KongDispatchStatePause, 1000, *now, *now, 9))
	require.NoError(t, err)
	require.ErrorIs(t, KongDispatchBudgetErr(&APIKey{ID: 7}), ErrKongDispatchPaused)

	// 关闭
	_, err = b.Put(ctx, kongDispatchSetting(KongDispatchStateOff, 0, *now, now.Add(time.Minute)))
	require.NoError(t, err)
	require.NoError(t, KongDispatchBudgetErr(&APIKey{ID: 7}))
	require.True(t, KongDispatchExempt(7))
}

func TestKongDispatchBudget_PutArbitration(t *testing.T) {
	b, _, now := newKongDispatchHarness(t)
	ctx := context.Background()
	first := kongDispatchSetting(KongDispatchStateAllow, 100, *now, *now)
	_, err := b.Put(ctx, first)
	require.NoError(t, err)

	_, err = b.Put(ctx, first)
	require.NoError(t, err, "同一份重发：结果相同")

	older := kongDispatchSetting(KongDispatchStateAllow, 500, *now, now.Add(-time.Minute))
	cur, err := b.Put(ctx, older)
	require.ErrorIs(t, err, ErrKongDispatchStale, "旧一轮迟到的设置不覆盖新的")
	require.InDelta(t, 100, cur.BudgetUSD, 1e-9)

	sameEvalBigger := kongDispatchSetting(KongDispatchStateAllow, 500, *now, *now)
	_, err = b.Put(ctx, sameEvalBigger)
	require.ErrorIs(t, err, ErrKongDispatchStale, "同一评估时刻、内容不同的放行不接受")

	sameEvalPause := kongDispatchSetting(KongDispatchStatePause, 100, *now, *now)
	_, err = b.Put(ctx, sameEvalPause)
	require.NoError(t, err, "同一轮评估里改设暂停可以盖过放行")
	require.ErrorIs(t, KongDispatchBudgetErr(&APIKey{ID: 7}), ErrKongDispatchPaused)

	_, err = b.Put(ctx, sameEvalPause)
	require.NoError(t, err, "暂停原样重发")
	otherPause := kongDispatchSetting(KongDispatchStatePause, 100, *now, *now, 7)
	_, err = b.Put(ctx, otherPause)
	require.ErrorIs(t, err, ErrKongDispatchStale, "同一评估时刻的另一份暂停不能改名单")
	_, err = b.Put(ctx, sameEvalBigger)
	require.ErrorIs(t, err, ErrKongDispatchStale, "同一评估时刻不能从暂停改回放行")
	require.ErrorIs(t, KongDispatchBudgetErr(&APIKey{ID: 7}), ErrKongDispatchPaused)
}

// 后台刷新读到的旧设置、空结果都不覆盖已生效的设置。
func TestKongDispatchBudget_PublishOnlyMovesForward(t *testing.T) {
	b, _, now := newKongDispatchHarness(t)
	allow := kongDispatchSetting(KongDispatchStateAllow, 100, *now, *now)
	pause := kongDispatchSetting(KongDispatchStatePause, 100, *now, *now)
	b.publish(&pause)
	b.publish(&allow) // 同一评估时刻、迟到的放行
	require.ErrorIs(t, KongDispatchBudgetErr(&APIKey{ID: 7}), ErrKongDispatchPaused)
	older := kongDispatchSetting(KongDispatchStateAllow, 100, *now, now.Add(-time.Hour))
	b.publish(&older)
	b.publish(nil)
	require.ErrorIs(t, KongDispatchBudgetErr(&APIKey{ID: 7}), ErrKongDispatchPaused)
	require.Equal(t, KongDispatchStatePause, b.View().Setting.State)
}

func TestKongDispatchBudget_ZeroBudgetAndExactBoundary(t *testing.T) {
	b, repo, now := newKongDispatchHarness(t)
	ctx := context.Background()
	repo.sumErr = errors.New("db down")
	_, err := b.Put(ctx, kongDispatchSetting(KongDispatchStateAllow, 0, *now, *now))
	require.NoError(t, err)
	require.ErrorIs(t, KongDispatchBudgetErr(&APIKey{ID: 7}), ErrKongDispatchExhausted, "额度为 0 的放行一律拒绝，不等累计")

	repo.sumErr = nil
	repo.rows = []kongDispatchFakeRow{{id: 1, key: 7, at: *now, usd: 0.7}}
	_, err = b.Put(ctx, kongDispatchSetting(KongDispatchStateAllow, 0.8, *now, now.Add(time.Minute)))
	require.NoError(t, err)
	require.NoError(t, KongDispatchBudgetErr(&APIKey{ID: 7}))
	repo.rows = append(repo.rows, kongDispatchFakeRow{id: 2, key: 7, at: *now, usd: 0.1})
	b.refresh(ctx)
	require.ErrorIs(t, KongDispatchBudgetErr(&APIKey{ID: 7}), ErrKongDispatchExhausted, "分批累加恰好用尽也拒绝")

	start := now.Add(time.Minute) // 新的起算时刻，累计重新算
	repo.rows = append(repo.rows, kongDispatchFakeRow{id: 3, key: 7, at: start, usd: 0.999999})
	_, err = b.Put(ctx, kongDispatchSetting(KongDispatchStateAllow, 1, start, now.Add(2*time.Minute)))
	require.NoError(t, err)
	require.NoError(t, KongDispatchBudgetErr(&APIKey{ID: 7}), "还剩百万分之一美元时放行")
}

// 整段重算失败时照常增量；明细被清理后累计不回落。
func TestKongDispatchBudget_RecountFailureAndCleanup(t *testing.T) {
	b, repo, now := newKongDispatchHarness(t)
	ctx := context.Background()
	repo.rows = []kongDispatchFakeRow{{id: 1, key: 7, at: *now, usd: 50}}
	_, err := b.Put(ctx, kongDispatchSetting(KongDispatchStateAllow, 100, now.Add(-time.Hour), *now))
	require.NoError(t, err)

	*now = now.Add(kongDispatchRecountEvery)
	repo.fullErr = errors.New("timeout")
	repo.rows = append(repo.rows, kongDispatchFakeRow{id: 2, key: 7, at: *now, usd: 60})
	b.refresh(ctx)
	require.InDelta(t, 110, *b.View().SpentUSD, 1e-9, "整段失败照常增量")
	require.ErrorIs(t, KongDispatchBudgetErr(&APIKey{ID: 7}), ErrKongDispatchExhausted)

	repo.fullErr = nil
	repo.rows = repo.rows[1:] // 明细被清理
	*now = now.Add(kongDispatchRecountEvery)
	b.refresh(ctx)
	require.InDelta(t, 110, *b.View().SpentUSD, 1e-9, "累计不回落")

	// 清理之后、整段重算之前又有新的用量：先增量再整段取大，新增的不丢
	repo.rows = append(repo.rows, kongDispatchFakeRow{id: 3, key: 7, at: *now, usd: 25})
	*now = now.Add(kongDispatchRecountEvery)
	b.refresh(ctx)
	require.InDelta(t, 135, *b.View().SpentUSD, 1e-9)
	*now = now.Add(kongDispatchRecountEvery)
	b.refresh(ctx)
	require.InDelta(t, 135, *b.View().SpentUSD, 1e-9, "之后增量与重算都不重复计")
}

// 累计查询慢的时候，新设的暂停照样马上生效；查询回来时设置已经换过，结果丢掉。
func TestKongDispatchBudget_SlowRecountDoesNotHoldPause(t *testing.T) {
	b, repo, now := newKongDispatchHarness(t)
	ctx := context.Background()
	_, err := b.Put(ctx, kongDispatchSetting(KongDispatchStateAllow, 100, *now, *now))
	require.NoError(t, err)
	repo.block = make(chan struct{})
	done := make(chan struct{})
	go func() {
		b.refresh(ctx)
		close(done)
	}()
	put := make(chan error, 1)
	go func() {
		_, err := b.Put(ctx, kongDispatchSetting(KongDispatchStatePause, 100, *now, *now))
		put <- err
	}()
	require.Eventually(t, func() bool {
		return errors.Is(KongDispatchBudgetErr(&APIKey{ID: 7}), ErrKongDispatchPaused)
	}, time.Second, time.Millisecond, "暂停不等累计查询")
	close(repo.block)
	require.NoError(t, <-put)
	<-done
	require.Equal(t, KongDispatchStatePause, b.View().Setting.State)
}

func TestKongDispatchResetsAtNearEvaluation(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 100_000_000, time.UTC)
	s := &KongDispatchBudgetSetting{NextEvalAt: time.Date(2026, 12, 16, 12, 0, 0, 900_000_000, time.UTC)}
	require.Equal(t, time.Date(2026, 12, 16, 12, 30, 1, 0, time.UTC), kongDispatchResetsAt(s, now), "不到一秒按已过去算，往后取整到秒")
	s.NextEvalAt = time.Date(2026, 12, 16, 12, 0, 1, 999_000_000, time.UTC)
	require.Equal(t, time.Date(2026, 12, 16, 12, 0, 2, 0, time.UTC), kongDispatchResetsAt(s, now.Add(898*time.Millisecond)),
		"按秒写出后不早于预计评估时刻")
	s.NextEvalAt = time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)
	require.Equal(t, s.NextEvalAt, kongDispatchResetsAt(s, now))
}

func TestKongDispatchBudget_SpendUnknownAllowsAndRecountsPeriodically(t *testing.T) {
	b, repo, now := newKongDispatchHarness(t)
	ctx := context.Background()
	repo.sumErr = errors.New("db down")
	repo.rows = []kongDispatchFakeRow{{id: 1, key: 7, at: *now, usd: 500}}
	_, err := b.Put(ctx, kongDispatchSetting(KongDispatchStateAllow, 100, now.Add(-time.Hour), *now))
	require.NoError(t, err)
	require.NoError(t, KongDispatchBudgetErr(&APIKey{ID: 7}), "累计还没算出来时按没用算")
	require.Nil(t, b.View().SpentUSD)

	repo.sumErr = nil
	b.refresh(ctx)
	require.ErrorIs(t, KongDispatchBudgetErr(&APIKey{ID: 7}), ErrKongDispatchExhausted)

	// 编号在前、提交在后的行：增量看不到，整段重算补上（编号 1 之后的行先按增量加上）
	repo.rows = append(repo.rows, kongDispatchFakeRow{id: 3, key: 7, at: *now, usd: 1})
	b.refresh(ctx)
	repo.rows = append(repo.rows, kongDispatchFakeRow{id: 2, key: 7, at: *now, usd: 10})
	b.refresh(ctx)
	require.InDelta(t, 501, *b.View().SpentUSD, 1e-9)
	*now = now.Add(kongDispatchRecountEvery)
	b.refresh(ctx)
	require.InDelta(t, 511, *b.View().SpentUSD, 1e-9)
}

func TestNormalizeKongDispatchBudgetSetting(t *testing.T) {
	at := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	ok := KongDispatchBudgetSetting{State: KongDispatchStateAllow, BudgetUSD: 10, StartAt: at, NextEvalAt: at.Add(time.Hour), EvaluatedAt: at,
		ExemptKeyIDs: []int64{9, 3, 9}}
	s, err := NormalizeKongDispatchBudgetSetting(ok)
	require.NoError(t, err)
	require.Equal(t, []int64{3, 9}, s.ExemptKeyIDs)

	// 与库里同样的精度：重发才比得上
	fine := ok
	fine.BudgetUSD, fine.EvaluatedAt = 1.1234567, at.Add(123456789*time.Nanosecond)
	s, err = NormalizeKongDispatchBudgetSetting(fine)
	require.NoError(t, err)
	require.Equal(t, 1.123457, s.BudgetUSD)
	require.Equal(t, 123456000, s.EvaluatedAt.Nanosecond())

	for _, bad := range []func(*KongDispatchBudgetSetting){
		func(s *KongDispatchBudgetSetting) { s.State = "open" },
		func(s *KongDispatchBudgetSetting) { s.BudgetUSD = -1 },
		func(s *KongDispatchBudgetSetting) { s.StartAt = time.Time{} },
		func(s *KongDispatchBudgetSetting) { s.NextEvalAt = s.EvaluatedAt },
		func(s *KongDispatchBudgetSetting) { s.ExemptKeyIDs = []int64{0} },
	} {
		c := ok
		c.ExemptKeyIDs = slices.Clone(ok.ExemptKeyIDs)
		bad(&c)
		_, err := NormalizeKongDispatchBudgetSetting(c)
		require.Error(t, err)
	}
}
