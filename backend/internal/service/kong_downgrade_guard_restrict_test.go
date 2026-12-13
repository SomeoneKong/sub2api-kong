//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"
)

// 账号被上游限制时的自动处理：判据、停用、复测各结论、接回、与降智处理的交接、恢复。仓储、上游与指纹测试同哨兵测试的假实现。

const kongRestrictModel = "gpt-6.1-sol"

type kongRestrictHarness struct {
	*kongGuardHarness
	usage  map[int64]float64 // 近 24 小时用量；没有的账号读不到
	since  time.Time         // 用量统计从什么时候开始
	broken map[int64]bool    // 不能接活的账号（额度用完等）
	rowID  int64
}

func newKongRestrictHarness(t *testing.T, restrictMode string, accounts int) *kongRestrictHarness {
	t.Helper()
	h := &kongRestrictHarness{kongGuardHarness: newKongGuardHarness(t, KongGuardModeOn), usage: map[int64]float64{}, since: kongGuardT0.Add(-72 * time.Hour),
		broken: map[int64]bool{}}
	h.g.cfg.RestrictMode = restrictMode
	h.g.usage24 = func(id int64, _ time.Time) (float64, time.Time, bool) {
		v, ok := h.usage[id]
		return v, h.since, ok
	}
	h.g.safeLine = func(time.Time) float64 { return 30 }
	h.g.servable = func(_ context.Context, acc *Account) bool { return acc.Schedulable && !h.broken[acc.ID] }
	h.fp.parts = map[int64][]KongFingerprintRunPart{}
	for id := int64(1); id <= int64(accounts); id++ {
		h.store.addAccount(id, true)
		h.usage[id] = 45
		h.fp.decided[id] = kongRestrictModel
		h.fp.parts[id] = []KongFingerprintRunPart{kongRestrictPart(20, 100)}
	}
	h.g.lastMaint = h.now
	h.watch()
	t.Cleanup(func() { kongRestrictRecovering.Store(nil) })
	return h
}

// watch 让哨兵从半小时前就盯着这些账号：判据只看盯上之后开始的请求。
func (h *kongRestrictHarness) watch() {
	now := h.now
	h.now = now.Add(-30 * time.Minute)
	h.g.refreshSnapshot()
	h.g.noteReleases()
	h.now = now
}

func kongRestrictPart(first, total int) KongFingerprintRunPart {
	return KongFingerprintRunPart{Valid: true, TextFirstMs: &first, LatencyMs: total}
}

// rows 写 n 条较长输出的请求，结束时刻从 at 起每条隔 1 分钟；held 为真时憋到最后才返回；会话轮流取 sessions 个。
func (h *kongRestrictHarness) rows(account int64, at time.Time, n, sessions int, held bool) {
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	for i := 0; i < n; i++ {
		h.rowID++
		first := int64(6000)
		if held {
			first = 59000
		}
		h.store.usage = append(h.store.usage, KongGuardUsageRow{ID: h.rowID, CreatedAt: at.Add(time.Duration(i) * time.Minute), AccountID: account,
			GroupID: 10, Model: kongRestrictModel, DurationMs: 60000, OutputTokens: 900, FirstTokenMs: first, SessionID: fmt.Sprintf("s%d", i%sessions)})
	}
}

// step 把时钟拨到 d 之后并跑一轮。各账号的探测都视为刚做过，用例只看被限制的处理。
func (h *kongRestrictHarness) step(d time.Duration) {
	h.now = h.now.Add(d)
	for id := range h.store.accounts {
		a := h.g.acct(id)
		a.lastVerdict, a.lastProbe = h.now, h.now
	}
	h.tick()
}

func (h *kongRestrictHarness) verdicts() []string {
	var out []string
	for _, ev := range h.store.eventsOf(KongGuardEventRestrictTest) {
		v, _ := ev.Detail["verdict"].(string)
		out = append(out, v)
	}
	return out
}

func TestKongRestrictCriterion(t *testing.T) {
	at := kongGuardT0
	row := func(min int, out, first, total int64, session string) KongGuardUsageRow {
		return KongGuardUsageRow{CreatedAt: at.Add(-time.Duration(min) * time.Minute), OutputTokens: out, FirstTokenMs: first, DurationMs: total, SessionID: session}
	}
	held := func(min int, s string) KongGuardUsageRow { return row(min, 900, 59000, 60000, s) }
	normal := func(min int, s string) KongGuardUsageRow { return row(min, 900, 6000, 60000, s) }
	cases := []struct {
		name string
		rows []KongGuardUsageRow
		want bool
	}{
		{"四条全憋住、两个会话", []KongGuardUsageRow{held(1, "a"), held(2, "a"), held(3, "a"), held(4, "b")}, true},
		{"只有三条", []KongGuardUsageRow{held(1, "a"), held(2, "a"), held(3, "b")}, false},
		{"只有一个会话", []KongGuardUsageRow{held(1, "a"), held(2, "a"), held(3, "a"), held(4, "a")}, false},
		{"没有会话标识的不算会话", []KongGuardUsageRow{held(1, "a"), held(2, "a"), held(3, "a"), held(4, "")}, false},
		{"另一个会话的请求是正常的", []KongGuardUsageRow{held(1, "a"), held(2, "a"), held(3, "a"), held(4, "a"), normal(5, "b")}, false},
		{"五条里四条（正好八成）", []KongGuardUsageRow{held(1, "a"), held(2, "a"), held(3, "a"), held(4, "b"), normal(5, "b")}, true},
		{"四条里三条", []KongGuardUsageRow{held(1, "a"), held(2, "a"), held(3, "b"), normal(4, "b")}, false},
		{"输出太短的不看", []KongGuardUsageRow{held(1, "a"), held(2, "a"), held(3, "b"), row(4, 700, 59000, 60000, "b")}, false},
		{"20 分钟以前的不看", []KongGuardUsageRow{held(1, "a"), held(2, "a"), held(3, "b"), held(20, "b")}, false},
		{"没有首字时间的不看", []KongGuardUsageRow{held(1, "a"), held(2, "a"), held(3, "b"), row(4, 900, 0, 60000, "b")}, false},
		{"首字正好占九成不算憋住", []KongGuardUsageRow{held(1, "a"), held(2, "a"), held(3, "b"), row(4, 900, 54000, 60000, "b")}, false},
	}
	for _, c := range cases {
		a := &kongGuardAcct{}
		for _, r := range c.rows {
			a.noteRestrictRow(r)
		}
		if got := a.restrictHitAt(at) != nil; got != c.want {
			t.Errorf("%s: 命中 = %v，应为 %v", c.name, got, c.want)
		}
	}
}

// 命中即停用：记录里有静置时长、复测时刻与当时的用量；静置期间不探测、不测指纹，到点且用量降下来才复测，恢复后减半接回。
func TestKongRestrictHoldQuietRelease(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.step(0)
	hold := h.store.hold(1)
	if h.store.schedulable(1) || hold == nil || hold.Stage != KongGuardStageRestricted || hold.QuietHours != 4 || hold.Pct24h == nil || *hold.Pct24h != 45 ||
		hold.NextTestAt == nil || !hold.NextTestAt.Equal(kongGuardT0.Add(4*time.Hour)) {
		t.Fatalf("停用记录 = %+v", hold)
	}
	if len(h.fp.runs) != 0 || h.probe.calls != 0 {
		t.Fatalf("静置期间发了模型请求：指纹 %v，探测 %d", h.fp.runs, h.probe.calls)
	}
	h.step(4 * time.Hour) // 到点，但近 24 小时用量还在安全线以上
	if len(h.fp.runs) != 0 {
		t.Fatalf("用量没降下来就复测了")
	}
	h.usage[1] = 29
	h.step(30 * time.Second)
	if want := []int64{1, 1, 1}; !reflect.DeepEqual(h.fp.runs, want) {
		t.Fatalf("复测 = %v，应对账号 1 跑 3 次", h.fp.runs)
	}
	if !h.store.schedulable(1) || h.store.hold(1) != nil {
		t.Fatalf("复测正常没有接回")
	}
	released := h.now
	if !kongRestrictRecoveringAt(1, released) || !kongRestrictRecoveringAt(1, released.Add(24*time.Hour-time.Second)) || kongRestrictRecoveringAt(1, released.Add(24*time.Hour)) {
		t.Fatalf("接回后应减半 24 小时")
	}
	h.step(30 * time.Second)
	if h.store.hold(1) != nil || len(h.store.eventsOf(KongGuardEventHumanRelease)) != 0 {
		t.Fatalf("接回之后又被停用，或被当成人工解除")
	}
}

// 复测有一份憋住就是没恢复：马上结束这一轮，6 小时后再测。
func TestKongRestrictStillHeld(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.usage[1] = 10
	h.step(0)
	h.fp.parts[1] = []KongFingerprintRunPart{kongRestrictPart(20, 100), kongRestrictPart(99, 100)}
	h.step(4 * time.Hour)
	if got := h.verdicts(); !reflect.DeepEqual(got, []string{kongRestrictHeld}) || len(h.fp.runs) != 1 {
		t.Fatalf("结论 = %v，跑了 %d 次", got, len(h.fp.runs))
	}
	if next := h.store.hold(1).NextTestAt; next == nil || !next.Equal(h.now.Add(6*time.Hour)) {
		t.Fatalf("下一轮 = %v", next)
	}
	h.step(6*time.Hour - time.Second)
	if len(h.fp.runs) != 1 {
		t.Fatalf("没到时刻就复测了")
	}
}

// 没有结论：1 小时后再测，连续 3 轮之后改成 6 小时；出现憋住的就清零。
func TestKongRestrictInconclusiveBackoff(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.usage[1] = 10
	h.step(0)
	h.fp.decided[1], h.fp.parts[1] = "", nil // 测试失败、没有一份完整回答
	for i, wait := range []time.Duration{time.Hour, time.Hour, 6 * time.Hour, 6 * time.Hour} {
		h.now = *h.store.hold(1).NextTestAt
		h.step(0)
		hold := h.store.hold(1)
		if hold.Inconclusive != i+1 || !hold.NextTestAt.Equal(h.now.Add(wait)) {
			t.Fatalf("第 %d 轮：%+v", i+1, hold)
		}
	}
	h.fp.parts[1] = []KongFingerprintRunPart{kongRestrictPart(99, 100)}
	h.step(6 * time.Hour)
	if hold := h.store.hold(1); hold.Inconclusive != 0 {
		t.Fatalf("有结论之后没有清零：%+v", hold)
	}
}

// 有人正在测同一个账号：这一轮不算，下一轮再来。
func TestKongRestrictTestBusy(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.usage[1] = 10
	h.step(0)
	h.fp.err = ErrKongFingerprintBusy
	h.step(4 * time.Hour)
	if len(h.verdicts()) != 0 || h.store.hold(1).Inconclusive != 0 {
		t.Fatalf("没测成也记了结论")
	}
	h.fp.err = errors.New("读账号失败")
	h.step(30 * time.Second)
	if got := h.verdicts(); !reflect.DeepEqual(got, []string{kongRestrictInconclusive}) {
		t.Fatalf("结论 = %v", got)
	}
	h.fp.err = nil
	h.step(time.Hour)
	if !h.store.schedulable(1) {
		t.Fatalf("恢复后没有接回")
	}
}

// 用量读不到、或统计是停用之后才开始的：停满 24 小时才复测。
func TestKongRestrictBlindUsage(t *testing.T) {
	for _, name := range []string{"读不到", "统计重新开始"} {
		h := newKongRestrictHarness(t, KongGuardModeOn, 4)
		h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
		h.step(0)
		if name == "读不到" {
			delete(h.usage, 1)
		} else {
			h.usage[1], h.since = 0, kongGuardT0.Add(time.Hour)
		}
		h.step(24*time.Hour - time.Minute)
		if len(h.fp.runs) != 0 {
			t.Fatalf("%s：没停满 24 小时就复测了", name)
		}
		h.step(time.Minute)
		if !h.store.schedulable(1) {
			t.Fatalf("%s：停满 24 小时没有复测接回", name)
		}
	}
}

// 复测测出降到 luna 档：转成确认降档，交人，不再自动复测；空出来的名额给别的账号。
func TestKongRestrictTestFindsLuna(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.usage[1] = 10
	h.step(0)
	h.fp.decided[1] = "gpt-5.6-luna"
	h.step(4 * time.Hour)
	hold := h.store.hold(1)
	if hold == nil || hold.Stage != KongGuardStageConfirmed || hold.NextTestAt != nil || h.store.schedulable(1) {
		t.Fatalf("停用记录 = %+v", hold)
	}
	h.step(48 * time.Hour)
	if len(h.fp.runs) != 1 || h.g.restrictHolds() != 0 {
		t.Fatalf("确认降档后还在复测：%v", h.fp.runs)
	}
}

// 名额（2 个）、剩余容量（3 个能接活的）不满足时只记事件，每小时一次。
func TestKongRestrictLimits(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 6)
	for id := int64(1); id <= 3; id++ {
		h.rows(id, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	}
	h.step(0)
	if n := h.g.restrictHolds(); n != 2 {
		t.Fatalf("停了 %d 个，应为 2", n)
	}
	hits := h.store.eventsOf(KongGuardEventRestrictHit)
	if len(hits) != 1 || hits[0].Detail["not_held"] != "quota" {
		t.Fatalf("名额满的记录 = %+v", hits)
	}
	h.step(30 * time.Second)
	if len(h.store.eventsOf(KongGuardEventRestrictHit)) != 1 {
		t.Fatalf("同一账号一小时内记了两次")
	}

	h = newKongRestrictHarness(t, KongGuardModeOn, 5)
	h.broken[4], h.broken[5] = true, true // 停掉 1 之后只剩 2、3 能接活
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.step(0)
	if !h.store.schedulable(1) {
		t.Fatalf("剩下的账号不够还是停了")
	}
	if hits := h.store.eventsOf(KongGuardEventRestrictHit); len(hits) != 1 || hits[0].Detail["not_held"] != "capacity" {
		t.Fatalf("容量不够的记录 = %+v", hits)
	}
	h.broken[4] = false
	h.step(30 * time.Second)
	if h.store.schedulable(1) {
		t.Fatalf("容量恢复后没有停用")
	}
}

// 只观察：命中只记事件；已经停着的照常走完。off：不判断。
func TestKongRestrictObserveAndOff(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeObserve, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.step(0)
	if !h.store.schedulable(1) {
		t.Fatalf("只观察时停用了账号")
	}
	if hits := h.store.eventsOf(KongGuardEventRestrictHit); len(hits) != 1 || hits[0].Detail["not_held"] != "observe" || hits[0].Detail["pct_24h"] != 45.0 {
		t.Fatalf("记录 = %+v", hits)
	}

	h = newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.usage[1] = 10
	h.step(0)
	h.g.cfg.RestrictMode = KongGuardModeObserve
	h.step(4 * time.Hour)
	if !h.store.schedulable(1) {
		t.Fatalf("改成只观察后，已经停着的账号没有走完")
	}

	h = newKongRestrictHarness(t, KongGuardModeOff, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.step(0)
	if !h.store.schedulable(1) || len(h.store.eventsOf(KongGuardEventRestrictHit)) != 0 {
		t.Fatalf("关掉之后仍在判断")
	}
}

// 接回后 72 小时内又命中：静置时间按 4、8、16、24 小时递增；过了 72 小时重新从 4 小时算。接回之前的请求不再作数。
func TestKongRestrictRepeatDoublesQuiet(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.usage[1] = 10
	for i, want := range []int{4, 8, 16, 24, 24} {
		h.rows(1, h.now.Add(time.Minute), 4, 2, true)
		h.step(10 * time.Minute)
		hold := h.store.hold(1)
		if hold == nil || hold.QuietHours != want {
			t.Fatalf("第 %d 次：%+v，应静置 %d 小时", i+1, hold, want)
		}
		h.step(time.Duration(want) * time.Hour)
		if !h.store.schedulable(1) {
			t.Fatalf("第 %d 次没有接回", i+1)
		}
		h.step(30 * time.Second)
		if h.store.hold(1) != nil {
			t.Fatalf("第 %d 次接回后按旧请求又停用了", i+1)
		}
	}
	h.now = h.now.Add(73 * time.Hour)
	h.rows(1, h.now.Add(time.Minute), 4, 2, true)
	h.step(10 * time.Minute)
	if hold := h.store.hold(1); hold == nil || hold.QuietHours != 4 {
		t.Fatalf("过了 72 小时：%+v", hold)
	}
}

// 人动过开关：处理结束，之前的请求不再作数；进行中的复测结论作废。
func TestKongRestrictHumanRelease(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.usage[1] = 10
	h.step(0)
	h.store.humanSet(1, true)
	h.step(30 * time.Second)
	if !h.store.schedulable(1) || h.store.hold(1) != nil {
		t.Fatalf("人打开之后又按旧请求停用了")
	}
	h.rows(1, h.now.Add(time.Minute), 4, 2, true)
	h.step(10 * time.Minute)
	if h.store.schedulable(1) {
		t.Fatalf("人打开之后的新请求命中，应再次停用")
	}
	h.g.refreshSnapshot()
	hold := h.store.hold(1)
	job := kongGuardJob{accountID: 1, rev: h.store.rev(1), op: hold.Op, restrict: true}
	h.store.humanSet(1, false)
	h.g.handleResult(h.g.run(job))
	if h.store.schedulable(1) || h.store.hold(1) != nil || kongRestrictRecoveringAt(1, h.now) {
		t.Fatalf("人关掉之后，旧复测的结论仍然生效")
	}
}

// 订阅结束：先放着，不复测、不占名额；续上之后接着复测接回。
func TestKongRestrictFreePlan(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.usage[1] = 10
	h.step(0)
	h.store.accounts[1].acc.Credentials = map[string]any{"plan_type": "free"}
	h.step(24 * time.Hour)
	if len(h.fp.runs) != 0 || h.g.restrictHolds() != 0 || h.store.schedulable(1) {
		t.Fatalf("订阅结束期间：复测 %v，占名额 %d", h.fp.runs, h.g.restrictHolds())
	}
	h.store.accounts[1].acc.Credentials = map[string]any{"plan_type": "pro"}
	h.step(30 * time.Second)
	if !h.store.schedulable(1) {
		t.Fatalf("续上之后没有复测接回")
	}
}

// 疑似降智停用后指纹正常：停用前 20 分钟命中过判据的转为被限制、从停用时起算静置；没命中的照常撤销。
func TestKongRestrictAfterSuspectCleared(t *testing.T) {
	for _, hit := range []bool{true, false} {
		h := newKongRestrictHarness(t, KongGuardModeOn, 4)
		if hit {
			h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
		}
		h.g.cfg.RestrictMode = KongGuardModeObserve // 先只记行，不让被限制的处理抢先停用
		h.step(0)
		h.g.cfg.RestrictMode = KongGuardModeOn
		h.fp.decided[1] = "" // 先测不出，拖过三小时才测出正常：停用前的证据从库里回读
		h.g.hold(h.g.snapshot[1], 0, KongGuardStageSuspect, "ticket_refused", h.now)
		h.runJobs()
		h.step(3 * time.Hour)
		h.fp.decided[1] = kongRestrictModel
		h.step(kongGuardRetest)
		hold := h.store.hold(1)
		if !hit {
			if hold != nil || !h.store.schedulable(1) {
				t.Fatalf("没命中判据时应照常撤销：%+v", hold)
			}
			continue
		}
		if hold == nil || hold.Stage != KongGuardStageRestricted || hold.NextFPAt != nil || !hold.NextTestAt.Equal(hold.HeldAt.Add(4*time.Hour)) || h.store.schedulable(1) {
			t.Fatalf("停用记录 = %+v", hold)
		}
		if len(h.store.eventsOf(KongGuardEventFalseAlarm)) != 0 {
			t.Fatalf("转为被限制时不应记误报")
		}
	}
}

// 检测任务在跑的时候账号因被限制停用，随后指纹测出 luna：转成确认降档。
func TestKongRestrictDetectFindsLuna(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.step(0)
	luna := kongGuardResult{job: kongGuardJob{accountID: 1, rev: 0, fp: true, purpose: kongGuardPurposeDetect}, startedAt: h.now,
		fpVerdict: kongGuardFPLuna, fpTestID: "t-9"}
	h.g.onFingerprint(luna)
	if hold := h.store.hold(1); hold == nil || hold.Stage != KongGuardStageConfirmed || hold.NextTestAt != nil || hold.FPTestID != "t-9" {
		t.Fatalf("停用记录 = %+v", hold)
	}

	// 人打开之后又因被限制停用：旧检测的结论不属于这一次。
	h = newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.step(0)
	h.store.humanSet(1, true)
	h.step(30 * time.Second)
	h.rows(1, h.now.Add(2*time.Minute), 4, 2, true)
	h.step(10 * time.Minute)
	h.g.onFingerprint(luna)
	if hold := h.store.hold(1); hold == nil || hold.Stage != KongGuardStageRestricted {
		t.Fatalf("旧检测的结论不应改动新的停用：%+v", hold)
	}
}

// 测出降档而写库失败：下一轮接着写，期间不复测，不会被后来的正常结果盖过去。
func TestKongRestrictLunaWriteRetry(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.usage[1] = 10
	h.step(0)
	h.fp.decided[1] = "gpt-5.6-luna"
	h.store.failUpdate = 2
	h.step(4 * time.Hour)
	h.fp.decided[1] = kongRestrictModel
	for i := 0; i < 3; i++ {
		h.step(30 * time.Second)
	}
	if hold := h.store.hold(1); hold == nil || hold.Stage != KongGuardStageConfirmed || len(h.fp.runs) != 1 || h.store.schedulable(1) {
		t.Fatalf("停用记录 = %+v，复测 %v", hold, h.fp.runs)
	}
}

// 指纹没有给出"正常"（测试中途失败、判到别的模型），正文不憋也不算恢复。
func TestKongRestrictNeedsNormalFingerprint(t *testing.T) {
	for _, decided := range []string{"", "gpt-9-other"} {
		h := newKongRestrictHarness(t, KongGuardModeOn, 4)
		h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
		h.usage[1] = 10
		h.step(0)
		h.fp.decided[1] = decided
		h.step(4 * time.Hour)
		if got := h.verdicts(); !reflect.DeepEqual(got, []string{kongRestrictInconclusive}) || h.store.schedulable(1) {
			t.Fatalf("指纹 %q：结论 = %v", decided, got)
		}
	}
}

// restart 换一个新的哨兵实例接着跑，模拟重启。
func (h *kongRestrictHarness) restart() {
	old := h.g
	h.g = newKongDowngradeGuard(old.cfg, h.store, h.store, h.probe, h.fp, func(int64) {})
	h.g.now, h.g.newOp, h.g.probeGap = old.now, old.newOp, 0
	h.g.usage24, h.g.safeLine, h.g.servable, h.g.lastMaint = old.usage24, old.safeLine, old.servable, h.now
}

// 判据只看盯上之后开始的请求：重启、账号停用后又启用、人动过开关，之前的都不算；之后的照常命中。用量行没读到的那一轮不判断。
func TestKongRestrictWatchesFromNow(t *testing.T) {
	for name, reset := range map[string]func(h *kongRestrictHarness){
		"重启": func(h *kongRestrictHarness) { h.restart() },
		"停用后又启用": func(h *kongRestrictHarness) {
			h.store.accounts[1].acc.Status = "inactive"
			h.step(30 * time.Second)
			h.store.accounts[1].acc.Status = StatusActive
		},
		"人关了又开": func(h *kongRestrictHarness) { h.store.humanSet(1, false); h.store.humanSet(1, true) },
	} {
		h := newKongRestrictHarness(t, KongGuardModeOn, 5)
		h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
		reset(h)
		h.step(30 * time.Second)
		if !h.store.schedulable(1) {
			t.Fatalf("%s：按之前的请求停用了", name)
		}
		h.rows(1, h.now.Add(2*time.Minute), 4, 2, true)
		h.store.failScan = 1
		h.step(6 * time.Minute)
		if !h.store.schedulable(1) {
			t.Fatalf("%s：用量行没读到就判断了", name)
		}
		h.step(30 * time.Second)
		if h.store.schedulable(1) {
			t.Fatalf("%s：之后的请求没有命中", name)
		}
	}
}

// 停用提交了而响应丢失、人马上又打开：下一轮按开关版本认出来，旧请求不作数。
func TestKongRestrictLostHoldThenHumanOpen(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.store.lostHold = true
	h.step(0)
	h.store.lostHold = false
	h.store.humanSet(1, true)
	h.step(30 * time.Second)
	if !h.store.schedulable(1) || len(h.store.eventsOf(KongGuardEventHold)) != 1 {
		t.Fatalf("人打开之后又按旧请求停用了")
	}
}

// 一小时内记过的命中，重启之后不重复记。
func TestKongRestrictNoteLimitSurvivesRestart(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeObserve, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.step(0)
	h.restart()
	h.step(30 * time.Second)
	h.rows(1, h.now.Add(2*time.Minute), 4, 2, true)
	h.step(6 * time.Minute)
	if n := len(h.store.eventsOf(KongGuardEventRestrictHit)); n != 1 {
		t.Fatalf("重启后重复记了命中：%d 条", n)
	}
}

// 复测期间账号被改成停用：测出的降档照样写下，改回来之后不再自动接回；停用本身不算人工解除。
func TestKongRestrictInactiveMeanwhile(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.usage[1] = 10
	h.step(0)
	hold := h.store.hold(1)
	h.store.accounts[1].acc.Status = "inactive"
	h.step(5 * time.Hour)
	if len(h.fp.runs) != 0 || len(h.store.eventsOf(KongGuardEventHumanRelease)) != 0 {
		t.Fatalf("停用期间：复测 %v，解除事件 %d", h.fp.runs, len(h.store.eventsOf(KongGuardEventHumanRelease)))
	}
	if res := h.g.run(kongGuardJob{accountID: 1, rev: 1, op: hold.Op, restrict: true}); res.restrict.Verdict != kongRestrictNotStarted {
		t.Fatalf("停用期间排队的复测仍然执行：%+v", res.restrict)
	}
	h.g.handleResult(kongGuardResult{job: kongGuardJob{accountID: 1, rev: 1, op: hold.Op, restrict: true},
		restrict: kongRestrictOutcome{Verdict: kongRestrictLuna, TestID: "t-9"}})
	h.store.accounts[1].acc.Status = StatusActive
	h.step(30 * time.Second)
	if got := h.store.hold(1); got == nil || got.Stage != KongGuardStageConfirmed || h.store.schedulable(1) {
		t.Fatalf("停用记录 = %+v", got)
	}
}

// 疑似降智停着时被改成停用又改回来：持有记录一直在，停用前的证据照样认得。
func TestKongRestrictSuspectInactiveMeanwhile(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.g.refreshSnapshot()
	h.fp.decided[1] = ""
	h.g.hold(h.g.snapshot[1], 0, KongGuardStageSuspect, "ticket_refused", h.now)
	h.runJobs()
	h.store.accounts[1].acc.Status = "inactive"
	h.step(30 * time.Second)
	h.store.accounts[1].acc.Status = StatusActive
	h.fp.decided[1] = kongRestrictModel
	h.usage[1] = 10 // 转入时用量已经降了，记的仍是停用时的
	h.step(kongGuardRetest)
	hold := h.store.hold(1)
	if hold == nil || hold.Stage != KongGuardStageRestricted || hold.Pct24h == nil || *hold.Pct24h != 45 || len(h.store.eventsOf(KongGuardEventHumanRelease)) != 0 {
		t.Fatalf("停用记录 = %+v", hold)
	}
}

// 停用提交了而响应丢失，同一时刻检测测出降档：等下一轮核实之后转成确认降档。
func TestKongRestrictLostHoldThenLuna(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.store.lostHold = true
	h.step(0)
	h.store.lostHold = false
	h.g.handleResult(kongGuardResult{job: kongGuardJob{accountID: 1, rev: 0, fp: true, purpose: kongGuardPurposeDetect}, startedAt: h.now,
		fpVerdict: kongGuardFPLuna, fpTestID: "t-9"})
	h.step(30 * time.Second)
	if hold := h.store.hold(1); hold == nil || hold.Stage != KongGuardStageConfirmed || hold.FPTestID != "t-9" {
		t.Fatalf("停用记录 = %+v", hold)
	}
}

// 复测结论写库失败：只重写结论、不重测，退避按得出结论的时刻算。
func TestKongRestrictVerdictWriteRetry(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.usage[1] = 10
	h.step(0)
	h.fp.parts[1] = []KongFingerprintRunPart{kongRestrictPart(99, 100)}
	h.store.failUpdate = 4
	h.step(4 * time.Hour)
	ended := h.now
	h.fp.parts[1] = []KongFingerprintRunPart{kongRestrictPart(20, 100)}
	for i := 0; i < 6; i++ {
		h.step(30 * time.Second)
	}
	hold := h.store.hold(1)
	if len(h.fp.runs) != 1 || hold == nil || !hold.NextTestAt.Equal(ended.Add(6*time.Hour)) {
		t.Fatalf("复测 %v，停用记录 = %+v", h.fp.runs, hold)
	}
	h.step(6 * time.Hour)
	if !h.store.schedulable(1) {
		t.Fatalf("退避之后没有接着复测接回")
	}
}

// 确认任务测出降档而写库失败：补写成功后本轮不再派发确认，也不会被后来的正常结论改掉。
func TestKongRestrictConfirmRetryKeepsLuna(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.g.refreshSnapshot()
	h.fp.decided[1] = "gpt-5.6-luna"
	h.store.failUpdate = 1
	h.g.hold(h.g.snapshot[1], 0, KongGuardStageSuspect, "ticket_refused", h.now)
	h.runJobs()
	h.fp.decided[1] = kongRestrictModel
	h.step(30 * time.Second)
	h.step(kongGuardRetest)
	if hold := h.store.hold(1); hold == nil || hold.Stage != KongGuardStageConfirmed || len(h.fp.runs) != 1 {
		t.Fatalf("停用记录 = %+v，指纹 %v", hold, h.fp.runs)
	}
	if res := h.g.run(kongGuardJob{accountID: 1, rev: 1, op: h.store.hold(1).Op, fp: true, purpose: kongGuardPurposeConfirm}); res.fpVerdict != kongGuardFPNotStarted {
		t.Fatalf("已确认降档的还在测：%+v", res)
	}
}

// 检测期间账号因被限制停用、随后又被改成停用：测出的降档照样写下。
func TestKongRestrictDetectLunaWhileInactive(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.step(0)
	h.store.accounts[1].acc.Status = "inactive"
	h.step(30 * time.Second)
	h.g.handleResult(kongGuardResult{job: kongGuardJob{accountID: 1, rev: 0, fp: true, purpose: kongGuardPurposeDetect}, startedAt: h.now,
		fpVerdict: kongGuardFPLuna, fpTestID: "t-9"})
	if hold := h.store.hold(1); hold == nil || hold.Stage != KongGuardStageConfirmed {
		t.Fatalf("停用记录 = %+v", hold)
	}
}

// 指纹已经正常、读停用前的用量失败：observe 照常撤销；on 留着结论、下一轮接着看，不重测指纹。
func TestKongRestrictEvidenceReadFails(t *testing.T) {
	for _, mode := range []string{KongGuardModeObserve, KongGuardModeOn} {
		h := newKongRestrictHarness(t, mode, 4)
		h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
		h.g.refreshSnapshot()
		h.g.hold(h.g.snapshot[1], 0, KongGuardStageSuspect, "ticket_refused", h.now)
		h.store.failScan = 1
		h.runJobs()
		if mode == KongGuardModeObserve {
			if !h.store.schedulable(1) {
				t.Fatalf("只观察时没有照常撤销")
			}
			continue
		}
		h.store.failScan = 0
		h.step(30 * time.Second)
		if hold := h.store.hold(1); hold == nil || hold.Stage != KongGuardStageRestricted || len(h.fp.runs) != 1 {
			t.Fatalf("停用记录 = %+v，指纹 %v", hold, h.fp.runs)
		}
	}
}

// 人打开之后又被疑似降智停掉：打开之前的请求不算证据，照常撤销。
func TestKongRestrictNewSuspectIgnoresOldEvidence(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.step(0)
	h.store.humanSet(1, true)
	h.step(30 * time.Second)
	h.g.hold(h.g.snapshot[1], h.store.rev(1), KongGuardStageSuspect, "ticket_refused", h.now)
	h.runJobs()
	if !h.store.schedulable(1) || h.store.hold(1) != nil {
		t.Fatalf("按打开之前的请求又停用了：%+v", h.store.hold(1))
	}
}

// 接回之后、下一次扫描之前开始的请求也算数。
func TestKongRestrictRepeatRightAfterRelease(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.usage[1] = 10
	h.step(0)
	h.step(4 * time.Hour)
	h.rows(1, h.now.Add(61*time.Second), 1, 1, true) // 接回后 1 秒开始
	h.rows(1, h.now.Add(62*time.Second), 1, 1, true)
	h.rows(1, h.now.Add(63*time.Second), 2, 2, true)
	h.step(30 * time.Second)
	h.step(3 * time.Minute)
	if hold := h.store.hold(1); hold == nil || hold.QuietHours != 8 {
		t.Fatalf("停用记录 = %+v", hold)
	}
}

// 第一次测完时人动了开关：这一轮不再往下测。
func TestKongRestrictTestStopsOnHumanChange(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.usage[1] = 10
	h.step(0)
	h.fp.onRun = func() { h.store.humanSet(1, false) }
	h.step(4 * time.Hour)
	if len(h.fp.runs) != 1 || len(h.verdicts()) != 0 || h.store.schedulable(1) {
		t.Fatalf("复测 %v，结论 %v", h.fp.runs, h.verdicts())
	}
}

// 有一份回答不完整：另几份正常也不算恢复。
func TestKongRestrictIncompletePart(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.usage[1] = 10
	h.step(0)
	h.fp.parts[1] = []KongFingerprintRunPart{{LatencyMs: 100}, kongRestrictPart(20, 100), kongRestrictPart(20, 100)}
	h.step(4 * time.Hour)
	if got := h.verdicts(); !reflect.DeepEqual(got, []string{kongRestrictInconclusive}) || h.store.schedulable(1) {
		t.Fatalf("结论 = %v", got)
	}
}

// 影子账号不算能接活的。
func TestKongRestrictShadowNotCounted(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	parent := int64(99)
	h.store.accounts[4].acc.ParentAccountID = &parent
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.step(0)
	if !h.store.schedulable(1) {
		t.Fatalf("只剩两个正常账号和一个影子，不应停用")
	}
}

// 疑似降智转入被限制，与直接停用走同一套名额和剩余账号检查；同一轮里连着转入也不超过 2 个。
func TestKongRestrictConversionLimits(t *testing.T) {
	suspect := func(h *kongRestrictHarness, ids ...int64) {
		for _, id := range ids {
			h.rows(id, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
		}
		h.g.cfg.RestrictMode = KongGuardModeObserve
		h.step(0)
		h.g.cfg.RestrictMode = KongGuardModeOn
		for _, id := range ids {
			h.g.hold(h.g.snapshot[id], 0, KongGuardStageSuspect, "ticket_refused", h.now)
		}
		h.runJobs() // 几个确认任务的结论在两次刷新快照之间连着处理
	}
	h := newKongRestrictHarness(t, KongGuardModeOn, 8)
	suspect(h, 1, 2, 3)
	n := 0
	for id := int64(1); id <= 3; id++ {
		if hold := h.store.hold(id); hold != nil && hold.Stage == KongGuardStageRestricted {
			n++
		}
	}
	if n != 2 || h.g.restrictHolds() != 2 {
		t.Fatalf("转入了 %d 个，应为 2", n)
	}

	h = newKongRestrictHarness(t, KongGuardModeOn, 3)
	suspect(h, 1)
	if !h.store.schedulable(1) || len(h.store.eventsOf(KongGuardEventFalseAlarm)) != 1 {
		t.Fatalf("剩下的账号不够，应照常撤销")
	}

	// 等指纹期间移出了服务分组：照常撤销。
	h = newKongRestrictHarness(t, KongGuardModeOn, 5)
	h.fp.decided[1] = ""
	suspect(h, 1)
	h.store.setGroup(1, false)
	h.fp.decided[1] = kongRestrictModel
	h.step(kongGuardRetest)
	if !h.store.schedulable(1) || h.store.hold(1) != nil {
		t.Fatalf("移出服务分组的账号不应转为被限制：%+v", h.store.hold(1))
	}
}

// 接回时减半先于写库生效；提交了而响应丢失时减半仍在，没接回成时撤掉。
func TestKongRestrictReleaseHalvesFirst(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.usage[1] = 10
	h.step(0)
	h.store.lostRelease = true
	h.step(4 * time.Hour)
	if !h.store.schedulable(1) || !kongRestrictRecoveringAt(1, h.now) {
		t.Fatalf("提交了而响应丢失：可调度 = %v，减半 = %v", h.store.schedulable(1), kongRestrictRecoveringAt(1, h.now))
	}

	h.store.lostRelease = false
	h.step(30 * time.Second)
	if !kongRestrictRecoveringAt(1, h.now) || len(h.fp.runs) != 3 || len(h.store.eventsOf(KongGuardEventHumanRelease)) != 0 {
		t.Fatalf("核实之后：减半 = %v，复测 %v", kongRestrictRecoveringAt(1, h.now), h.fp.runs)
	}

	h = newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.usage[1] = 10
	h.step(0)
	h.store.failKind[KongGuardEventRestrictRelease] = true // 没提交成：下一轮接着提交，不重测
	h.step(4 * time.Hour)
	h.step(30 * time.Second)
	if h.store.schedulable(1) || len(h.fp.runs) != 3 {
		t.Fatalf("接回没写成：可调度 = %v，复测 %v", h.store.schedulable(1), h.fp.runs)
	}
	h.store.humanSet(1, true) // 这时人自己打开：不留着没生效过的减半
	h.step(30 * time.Second)
	if !h.store.schedulable(1) || kongRestrictRecoveringAt(1, h.now) {
		t.Fatalf("没接回成却留着减半")
	}
}

// 停用之前就排进队列的探测与检测，停用之后不再发请求。
func TestKongRestrictQueuedJobsSkip(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.step(0)
	if res := h.g.run(kongGuardJob{accountID: 1, trigger: "passive"}); res.probe.Verdict != kongGuardProbeInconclusive {
		t.Fatalf("探测 = %+v", res.probe)
	}
	if res := h.g.run(kongGuardJob{accountID: 1, fp: true, purpose: kongGuardPurposeDetect}); res.fpVerdict != kongGuardFPNotStarted {
		t.Fatalf("检测 = %+v", res)
	}
	if h.probe.calls != 0 || len(h.fp.runs) != 0 {
		t.Fatalf("静置期间发了请求")
	}
}

// 服务分组外的账号只记录。
func TestKongRestrictOutsideGroup(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 5)
	h.store.setGroup(1, false)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.step(0)
	hits := h.store.eventsOf(KongGuardEventRestrictHit)
	if !h.store.schedulable(1) || len(hits) != 1 || hits[0].Detail["not_held"] != "outside_group" {
		t.Fatalf("记录 = %+v", hits)
	}
}

// 重启：减半的期限、上次静置的时长从事件恢复；停着的账号接着走，不算人工解除。
func TestKongRestrictRestore(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.store.events = append(h.store.events, KongGuardEvent{AccountID: 1, Op: "op-x", Kind: KongGuardEventRestrictRelease, CreatedAt: kongGuardT0.Add(-time.Hour),
		Detail: map[string]any{"recover_until": kongGuardT0.Add(23 * time.Hour).Format(time.RFC3339Nano), "quiet_hours": 8.0}})
	h.restart()
	h.watch()
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.step(0)
	if !kongRestrictRecoveringAt(1, kongGuardT0.Add(22*time.Hour)) || kongRestrictRecoveringAt(1, kongGuardT0.Add(23*time.Hour)) {
		t.Fatalf("减半期限没有恢复")
	}
	if hold := h.store.hold(1); hold == nil || hold.QuietHours != 16 {
		t.Fatalf("再犯的静置时长没有按上次加倍：%+v", hold)
	}
	if len(h.store.eventsOf(KongGuardEventHumanRelease)) != 0 {
		t.Fatalf("停着的账号被当成人工解除")
	}
}

// 写库结果不明：停用提交了但报错，下一轮核实后接着处理，不重复停用。
func TestKongRestrictLostHold(t *testing.T) {
	h := newKongRestrictHarness(t, KongGuardModeOn, 4)
	h.rows(1, kongGuardT0.Add(-5*time.Minute), 4, 2, true)
	h.store.lostHold = true
	h.step(0)
	h.store.lostHold = false
	h.usage[1] = 10
	h.step(30 * time.Second)
	if len(h.store.eventsOf(KongGuardEventHold)) != 1 || h.store.hold(1) == nil {
		t.Fatalf("重复停用，或没认出已经提交的停用")
	}
	h.step(4 * time.Hour)
	if !h.store.schedulable(1) {
		t.Fatalf("核实后没有接着复测接回")
	}
}

// 接回期间至少按重度限速；发布里没有热度规则、或已退回旧算法时不生效。
func TestKongRestrictRecoveringHotLevel(t *testing.T) {
	now := kongGuardT0
	m := map[int64]time.Time{1: now.Add(time.Hour)}
	kongRestrictRecovering.Store(&m)
	t.Cleanup(func() { kongRestrictRecovering.Store(nil) })
	if e := kongHotEffectOf(nil, nil, 1, now); e.Level != 0 || e.Rules != nil {
		t.Fatalf("没有计划时 = %+v", e)
	}
	rules := &KongHotRules{Mode: KongHotModeObserve}
	st := &kongPlanState{dispatch: &KongPlanDispatch{GatewayRules: &KongGatewayRules{Hot: rules}}}
	if e := kongHotEffectOf(st, nil, 1, now); e.Level != 0 {
		t.Fatalf("退回旧算法时 = %+v", e)
	}
	st.dispatch.HasFallback = true
	if e := kongHotEffectOf(st, nil, 1, now); e.Level != kongHotLevelHeavy || e.Rules != rules || e.Paused {
		t.Fatalf("接回期间 = %+v", e)
	}
	if e := kongHotEffectOf(st, nil, 2, now); e.Level != 0 {
		t.Fatalf("别的账号 = %+v", e)
	}
	if e := kongHotEffectOf(st, nil, 1, now.Add(time.Hour)); e.Level != 0 {
		t.Fatalf("期满 = %+v", e)
	}
}

// 静置期间指纹巡测跳过这个账号。
func TestKongRestrictMonitorSkips(t *testing.T) {
	a := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Extra: map[string]any{}}
	if !kongFPMInScope(a) {
		t.Fatalf("普通账号应在巡测范围内")
	}
	for stage, want := range map[string]bool{KongGuardStageRestricted: false, KongGuardStageSuspect: true, KongGuardStageConfirmed: true} {
		a.Extra["kong_downgrade_guard_hold"] = map[string]any{"op": "x", "stage": stage}
		if got := kongFPMInScope(a); got != want {
			t.Errorf("%s：在范围内 = %v，应为 %v", stage, got, want)
		}
	}
}

// 近 24 小时用量、安全线与能不能接活，取自真实的节奏快照与计划状态。
func TestKongRestrictRuntimeReads(t *testing.T) {
	ctx := context.Background()
	if kongGuardServable(ctx, &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true}) {
		t.Fatalf("计划组件没装上时不应算能接活")
	}
	h := newKongPlanTierHarness(t)
	acc := h.account(50, 10)
	if !kongGuardServable(ctx, acc) {
		t.Fatalf("有周额度的账号应能接活")
	}
	acc.Credentials["plan_type"] = "free"
	if kongGuardServable(ctx, acc) {
		t.Fatalf("订阅结束的账号不能接活")
	}
	short := h.account(50, 95) // 周额度还有，5h 到了自动暂停线
	short.Extra["auto_pause_5h_threshold"] = 0.9
	if kongGuardServable(ctx, short) {
		t.Fatalf("5h 到停调线的账号不能接活")
	}
	stopped := h.account(99, 10) // 到停调阈值，credits 不许用
	h.control(t, 2, `"on"`, "[2]", 0)
	if kongGuardServable(ctx, stopped) {
		t.Fatalf("没有周额度也没有可用 credits 的账号不能接活")
	}

	since := h.now.Add(-48 * time.Hour)
	base := kongPaceAccountState{Plan: "pro", HasWindow: true, WindowMinutes: 10080, ResetAt: h.reset, WindowSeq: 4, TrackedSince: since,
		Rises: []kongPaceRise{{At: h.now.Add(-30 * time.Hour), Points: 9}, {At: h.now.Add(-3 * time.Hour), Points: 25}}}
	read := func(change func(st *kongPaceAccountState)) (float64, time.Time, bool) {
		st := base
		change(&st)
		h.setPace(1, st)
		return kongGuardUsage24(1, h.now)
	}
	if pct, at, ok := read(func(*kongPaceAccountState) {}); !ok || pct != 25 || !at.Equal(since) {
		t.Fatalf("用量 = %v %v %v", pct, at, ok)
	}
	if _, _, ok := read(func(st *kongPaceAccountState) { st.HasWindow = false }); ok {
		t.Fatalf("没有周额度读数时不应当成 0")
	}
	if _, _, ok := read(func(st *kongPaceAccountState) { st.UnknownUntil = h.now.Add(time.Hour) }); ok {
		t.Fatalf("有一段消耗换算不了时应算读不到")
	}
	if _, _, ok := read(func(st *kongPaceAccountState) { st.HasWindow, st.Inactive = false, true }); !ok {
		t.Fatalf("没开窗是已知的状态")
	}
	if _, _, ok := kongGuardUsage24(2, h.now); ok {
		t.Fatalf("没有的账号应算读不到")
	}
	if _, _, ok := kongGuardUsage24(1, h.now.Add(kongRestrictUsageMaxAge+time.Second)); ok {
		t.Fatalf("快照停更应算读不到")
	}
	if got := kongGuardSafeLine(h.now); got != kongRestrictDefaultLine {
		t.Fatalf("没有倾斜规则时的安全线 = %v", got)
	}
}
