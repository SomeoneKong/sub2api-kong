package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"
)

// 账号被上游限制时的自动处理（降档哨兵的一部分，设计见 DESIGN-account-downgrade-guard.md 第 8 节）：上游把较长的输出憋到生成完
// 才一次返回，客户端会空等、超时重试。发现后停用、静置、复测，恢复后减半接回 24 小时。停用记录与降智共用一条，多一个阶段
// restricted。状态判断与写库同样只在主循环里做，复测在工作协程里跑。
//
// 两条规则管住各种交错：判据只看本进程盯上这个账号之后开始的请求，重启、账号重新出现、有人动过开关都重新算起；得出了结论而没写成
// 的，留到下一轮按库里的现状再写（redo），期间不对这个账号派发新任务。

const (
	kongRestrictWindow      = 20 * time.Minute // 判据看多长时间内的请求
	kongRestrictMinOutput   = 700              // 输出超过这么多 token 的才算较长输出
	kongRestrictMinRows     = 4
	kongRestrictMinSessions = 2 // 憋住的请求至少来自几个会话
	// 首字时间占总时长超过它算憋住。12-06 至 12-13 的数据：输出 400 token 以上时，正常账号超过它的不到 0.1%，被限制的账号 99.8%。
	kongRestrictHeldRatio = 0.9
	kongRestrictHeldShare = 0.8
	kongRestrictNoteEvery = time.Hour // 命中而不停用时，同一账号多久记一次

	kongRestrictHoldMax = 2 // 处在这个阶段的账号最多几个
	kongRestrictMinLeft = 3 // 停了之后服务分组里至少还要剩几个能接活的

	kongRestrictQuiet        = 4 * time.Hour  // 静置多久后第一次复测
	kongRestrictQuietMax     = 24 * time.Hour // 再犯加倍的上限
	kongRestrictRetest       = 6 * time.Hour  // 没恢复时多久后再测
	kongRestrictRetry        = time.Hour      // 没有结论时多久后再测
	kongRestrictRetryMax     = 3              // 连续几轮没有结论之后改按 kongRestrictRetest 测，并告警
	kongRestrictTests        = 3              // 一轮复测跑几次指纹测试
	kongRestrictRecover      = 24 * time.Hour // 接回后减半多久
	kongRestrictRepeat       = 72 * time.Hour // 接回后多久内又命中算再犯
	kongRestrictBlindCool    = 24 * time.Hour // 近 24 小时用量读不到时，停满这么久才复测
	kongRestrictUsageMaxAge  = 10 * time.Minute
	kongRestrictDefaultLine  = 30.0 // 发布里没有倾斜规则时用的安全线
	kongRestrictHeldEvidence = "output_held"
)

// 复测的结论。
const (
	kongRestrictHeld         = "held"
	kongRestrictNormal       = "normal"
	kongRestrictInconclusive = "inconclusive"
	kongRestrictLuna         = "luna"
	kongRestrictNotStarted   = "not_started"
)

// kongRestrictRow 是一条较长输出的请求。
type kongRestrictRow struct {
	at      time.Time // 结束时刻
	started time.Time
	session string
	held    bool
}

// kongRestrictHit 是命中判据的证据。
type kongRestrictHit struct {
	rows, held, sessions int
	first                time.Time // 最早一条憋住的请求的开始时刻
}

// kongRestrictOutcome 是一轮复测的结论与明细。
type kongRestrictOutcome struct {
	Verdict string
	TestID  string
	Detail  []map[string]any
}

// kongRestrictIsHeld 判断一次输出是不是憋到最后才返回：首字时间占总时长的比例超过 kongRestrictHeldRatio。
func kongRestrictIsHeld(firstMs, totalMs int64) bool {
	return float64(firstMs) > kongRestrictHeldRatio*float64(totalMs)
}

// noteRestrictRow 记下一条较长输出的请求。
func (a *kongGuardAcct) noteRestrictRow(row KongGuardUsageRow) {
	if row.OutputTokens <= kongRestrictMinOutput || row.FirstTokenMs <= 0 || row.DurationMs <= 0 || row.StartedAt().Before(a.restrictFrom) {
		return
	}
	a.longRows = append(a.longRows, kongRestrictRow{at: row.CreatedAt, started: row.StartedAt(), session: row.SessionID,
		held: kongRestrictIsHeld(row.FirstTokenMs, row.DurationMs)})
}

// restrictHitAt 判断 at 之前 20 分钟的较长输出是否命中判据，没命中返回 nil。没有会话标识的请求不计入会话数。
func (a *kongGuardAcct) restrictHitAt(at time.Time) *kongRestrictHit {
	h := &kongRestrictHit{}
	sessions := map[string]bool{}
	for _, r := range a.longRows {
		if r.at.After(at) || !r.at.After(at.Add(-kongRestrictWindow)) {
			continue
		}
		h.rows++
		if !r.held {
			continue
		}
		h.held++
		if r.session != "" {
			sessions[r.session] = true
		}
		if h.first.IsZero() || r.started.Before(h.first) {
			h.first = r.started
		}
	}
	h.sessions = len(sessions)
	if h.rows < kongRestrictMinRows || float64(h.held) < kongRestrictHeldShare*float64(h.rows) || h.sessions < kongRestrictMinSessions {
		return nil
	}
	return h
}

func (a *kongGuardAcct) pruneRestrictRows(now time.Time) {
	keep := a.longRows[:0]
	for _, r := range a.longRows {
		if now.Sub(r.at) <= kongRestrictWindow {
			keep = append(keep, r)
		}
	}
	a.longRows = keep
}

// restrictForget 划下界线：之前开始的请求不再作数。
func (a *kongGuardAcct) restrictForget(now time.Time) {
	a.longRows, a.restrictFrom = nil, now
}

// restrictQuiet 是这次停用要静置多久：上一次接回后 72 小时内又命中的加倍，最长 24 小时。
func (a *kongGuardAcct) restrictQuiet(now time.Time) time.Duration {
	if a.restrictReleased.IsZero() || now.Sub(a.restrictReleased) > kongRestrictRepeat || a.restrictLastQuiet <= 0 {
		return kongRestrictQuiet
	}
	q := 2 * a.restrictLastQuiet
	if q > kongRestrictQuietMax {
		q = kongRestrictQuietMax
	}
	return q
}

// kongRestrictRecovering 是正在减半接回的账号与减半的截止时刻，热度限速按它取重度（kong_plan_hot.go）。
var kongRestrictRecovering atomic.Pointer[map[int64]time.Time]

func kongRestrictRecoveringAt(id int64, now time.Time) bool {
	m := kongRestrictRecovering.Load()
	return m != nil && now.Before((*m)[id])
}

func (g *KongDowngradeGuard) publishRecovering(now time.Time) {
	m := map[int64]time.Time{}
	for id, a := range g.accts {
		if now.Before(a.recoverUntil) {
			m[id] = a.recoverUntil
		}
	}
	kongRestrictRecovering.Store(&m)
}

// restoreRestrict 从事件表恢复减半的期限、上一次静置的时长与上次记命中的时刻。减半期限以事件为准：接回没提交成的，先行发布的减半
// 在这里撤掉。
func (g *KongDowngradeGuard) restoreRestrict(ctx context.Context, now time.Time) error {
	events, err := g.store.RecentEvents(ctx, []string{KongGuardEventRestrictRelease, KongGuardEventRestrictHit}, now.Add(-kongRestrictRepeat))
	if err != nil {
		return err
	}
	for _, a := range g.accts {
		a.recoverUntil = time.Time{}
	}
	for _, ev := range events {
		a := g.acct(ev.AccountID)
		if ev.Kind == KongGuardEventRestrictHit {
			if _, noted := ev.Detail["not_held"]; noted && ev.CreatedAt.After(a.restrictNoted) {
				a.restrictNoted = ev.CreatedAt
			}
			continue
		}
		a.restrictReleased, a.recoverUntil = ev.CreatedAt, kongGuardParseTime(ev.Detail["recover_until"])
		if n, ok := ev.Detail["quiet_hours"].(float64); ok {
			a.restrictLastQuiet = time.Duration(n) * time.Hour
		}
		if ev.Op != "" && a.knownOp == ev.Op {
			a.knownOp = "" // 这次接回其实提交了（当时写库返回了错误）
		}
	}
	g.publishRecovering(now)
	return nil
}

// kongGuardRestricted 报告账号是否正因被上游限制而静置：这期间不对它发任何模型请求（指纹巡测据此跳过）。
func kongGuardRestricted(acc *Account) bool {
	if acc == nil {
		return false
	}
	h := kongGuardHoldFromExtra(acc.Extra)
	return h != nil && h.Stage == KongGuardStageRestricted
}

// restrictHolds 数处在这个阶段的账号。订阅已结束的不占名额：它本来就接不了活。
func (g *KongDowngradeGuard) restrictHolds() int {
	n := 0
	for _, acc := range g.snapshot {
		if kongGuardRestricted(acc) && !kongGuardFreePlan(acc) {
			n++
		}
	}
	return n
}

// restrictCapacity 报告停掉 id 之后，服务分组里是否还剩至少 kongRestrictMinLeft 个能接活的账号。现读账号，不用本轮的快照；影子账号与
// Agent Identity 账号不算（快照里没有）。
func (g *KongDowngradeGuard) restrictCapacity(id int64) bool {
	ctx, cancel := g.dbCtx()
	defer cancel()
	left := 0
	for other := range g.members {
		if other == id || g.snapshot[other] == nil {
			continue
		}
		acc, err := g.accounts.GetByID(ctx, other)
		if err != nil || acc == nil || !kongGuardInGroup(acc, g.cfg.GroupID) || kongGuardHoldFromExtra(acc.Extra) != nil {
			continue
		}
		if g.servable(ctx, acc) {
			if left++; left >= kongRestrictMinLeft {
				return true
			}
		}
	}
	return false
}

// kongGuardFreePlan 报告账号的订阅是否已结束（套餐降为 free）。
func kongGuardFreePlan(acc *Account) bool {
	return strings.EqualFold(strings.TrimSpace(acc.GetCredential("plan_type")), "free")
}

// kongGuardServable 报告账号此刻能不能接活：订阅没结束，基础可调度，5h 与周额度没到停调线（credits 可用时不看周额度）。计划组件还没
// 装上（刚启动）时看不出额度，按不能接算，停用等下一轮。
func kongGuardServable(ctx context.Context, acc *Account) bool {
	rt := kongPlanRuntimeNow()
	return rt != nil && !kongGuardFreePlan(acc) && rt.serviceable(ctx, acc, rt.now())
}

// kongGuardUsage24 读账号近 24 小时用掉周额度的百分之几，与从什么时候开始统计的。节奏状态没有这个账号、停更、没有周额度读数，
// 或有一段消耗换算不了时为 false。
func kongGuardUsage24(id int64, now time.Time) (float64, time.Time, bool) {
	rt := kongPlanRuntimeNow()
	if rt == nil || rt.pace == nil {
		return 0, time.Time{}, false
	}
	snap := rt.pace.snapshot.Load()
	if snap == nil || now.Sub(snap.at) > kongRestrictUsageMaxAge {
		return 0, time.Time{}, false
	}
	f, ok := snap.accounts[id]
	if !ok || (!f.State.HasWindow && !f.State.Inactive) || now.Before(f.State.UnknownUntil) {
		return 0, time.Time{}, false
	}
	return kongPaceIncrease(&f.State, now, 24*time.Hour), f.State.TrackedSince, true
}

// kongGuardSafeLine 是单号安全线：倾斜规则里近 24 小时的让位线终点，发布里没有时用缺省值。
func kongGuardSafeLine(now time.Time) float64 {
	if rt := kongPlanRuntimeNow(); rt != nil && rt.store != nil {
		if r := rt.store.current().tiltRules(now); r != nil {
			return r.SoftLine.H24.Full
		}
	}
	return kongRestrictDefaultLine
}

// restrictCooled 报告停着的账号近 24 小时用量是否已降到安全线以下。读不到、或统计是停用之后才重新开始的，等停满 24 小时。
func (g *KongDowngradeGuard) restrictCooled(id int64, h *KongGuardHold, now time.Time) bool {
	pct, since, ok := g.usage24(id, now)
	if !ok || since.After(h.HeldAt) {
		return now.Sub(h.HeldAt) >= kongRestrictBlindCool
	}
	return pct < g.safeLine(now)
}

// restrictTick 是每轮的处理：推进已经停着的账号，再看有没有新命中的。RestrictMode 为 observe 时不新停用，已经停着的照常走完。
func (g *KongDowngradeGuard) restrictTick(now time.Time) {
	for _, a := range g.accts {
		a.pruneRestrictRows(now)
	}
	if g.cfg.RestrictMode == KongGuardModeOff {
		return
	}
	g.publishRecovering(now)
	if g.cfg.Mode == KongGuardModeOn {
		for id, acc := range g.snapshot {
			if h := kongGuardHoldFromExtra(acc.Extra); h != nil && h.Stage == KongGuardStageRestricted {
				g.advanceRestricted(id, acc, h, now)
			}
		}
	}
	if !g.scanOK {
		return // 这一轮没读到用量行
	}
	for id, acc := range g.snapshot {
		if !g.restored {
			return // 上一次写库的结果不明，持有记录与名额要等下一轮重新核实
		}
		if acc.Schedulable && kongGuardHoldFromExtra(acc.Extra) == nil {
			if hit := g.acct(id).restrictHitAt(now); hit != nil {
				g.onRestrictHit(acc, hit, now)
			}
		}
	}
}

// advanceRestricted 推进一个静置中的账号：到了复测时刻、用量也降下来了就派发复测。订阅已结束的先放着，续上之后接着走。
func (g *KongDowngradeGuard) advanceRestricted(id int64, acc *Account, h *KongGuardHold, now time.Time) {
	if kongGuardFreePlan(acc) || (h.NextTestAt != nil && now.Before(*h.NextTestAt)) || !g.restrictCooled(id, h, now) || g.bankProblem() != nil {
		return
	}
	g.dispatch(kongGuardJob{accountID: id, rev: kongGuardRevOf(acc.Extra), op: h.Op, restrict: true, trigger: "restrict"})
}

// restrictRefuse 是现在不能因被限制停用这个账号的原因；能停时为空串。直接停用与由疑似降智转入共用。
func (g *KongDowngradeGuard) restrictRefuse(id int64) string {
	switch {
	case !g.members[id]:
		return "outside_group"
	case g.cfg.Mode != KongGuardModeOn || g.cfg.RestrictMode != KongGuardModeOn:
		return "observe"
	case g.restrictHolds() >= kongRestrictHoldMax:
		return "quota"
	case !g.restrictCapacity(id):
		return "capacity"
	}
	return ""
}

// onRestrictHit 处理一次命中：能停就停，不能停就记事件并告警。
func (g *KongDowngradeGuard) onRestrictHit(acc *Account, hit *kongRestrictHit, now time.Time) {
	if reason := g.restrictRefuse(acc.ID); reason != "" {
		g.noteRestrictHit(acc.ID, hit, reason, g.pct24(acc.ID, now), now)
		return
	}
	g.holdRestricted(acc, hit, now)
}

// noteRestrictHit 记一次命中而没有停用，同一账号每小时最多一次。pct 是命中时的近 24 小时用量，读不到时为 nil。
func (g *KongDowngradeGuard) noteRestrictHit(id int64, hit *kongRestrictHit, reason string, pct *float64, now time.Time) {
	a := g.acct(id)
	if now.Sub(a.restrictNoted) < kongRestrictNoteEvery {
		return
	}
	a.restrictNoted = now
	detail := hit.detail()
	detail["not_held"], detail["pct_24h"] = reason, pct
	g.event(KongGuardEvent{AccountID: id, Kind: KongGuardEventRestrictHit, Detail: detail})
	slog.Warn("kong downgrade guard: 账号疑似被上游限制（输出憋到最后才返回），没有停用", "account_id", id, "reason", reason,
		"rows", hit.rows, "held", hit.held, "sessions", hit.sessions)
}

func (h *kongRestrictHit) detail() map[string]any {
	return map[string]any{"rows": h.rows, "held_rows": h.held, "sessions": h.sessions, "first_at": h.first.UTC()}
}

// pct24 是账号此刻近 24 小时用掉周额度的百分之几，读不到时为 nil。
func (g *KongDowngradeGuard) pct24(id int64, now time.Time) *float64 {
	if v, _, ok := g.usage24(id, now); ok {
		return &v
	}
	return nil
}

// holdRestricted 停用一个命中的账号并写 hold 事件（同一事务）。写库失败时下一轮重新判断。
func (g *KongDowngradeGuard) holdRestricted(acc *Account, hit *kongRestrictHit, now time.Time) {
	op := g.newOp()
	quiet, pct := g.acct(acc.ID).restrictQuiet(now), g.pct24(acc.ID, now)
	next := now.Add(quiet).UTC()
	h := KongGuardHold{Op: op, Stage: KongGuardStageRestricted, Evidence: kongRestrictHeldEvidence, HeldAt: now.UTC(),
		QuietHours: int(quiet / time.Hour), NextTestAt: &next, Pct24h: pct}
	detail := hit.detail()
	for k, v := range map[string]any{"stage": h.Stage, "evidence": h.Evidence, "held_at": now.UTC(), "window_from": hit.first.UTC(), "window_unknown": false,
		"group_id": g.cfg.GroupID, "account_name": acc.Name, "quiet_hours": h.QuietHours, "pct_24h": pct} {
		detail[k] = v
	}
	rev := kongGuardRevOf(acc.Extra)
	ctx, cancel := g.dbCtx()
	defer cancel()
	held, err := g.store.Hold(ctx, KongGuardHoldInput{AccountID: acc.ID, GroupID: g.cfg.GroupID, ExpectedRev: rev, Hold: h,
		Event: KongGuardEvent{AccountID: acc.ID, Op: op, Kind: KongGuardEventHold, Detail: detail}})
	if err != nil {
		slog.Error("kong downgrade guard: 停用被限制的账号失败，下一轮重新判断", "account_id", acc.ID, "error", err)
		g.restored = false
		return
	}
	if !held {
		g.skip(acc.ID, "condition_changed")
		return
	}
	g.sync(acc.ID)
	g.acct(acc.ID).knownOp = op
	kongGuardNoteHold(acc, h, rev+1)
	slog.Warn("kong downgrade guard: 账号被上游限制（输出憋到最后才返回），已停用", "account_id", acc.ID, "op", op, "rows", hit.rows, "held", hit.held,
		"sessions", hit.sessions, "quiet_hours", h.QuietHours)
}

// kongGuardNoteHold 把刚写进库的持有记录与版本同步到本轮快照，下一次刷新之前的判断（名额、版本）按它来。
func kongGuardNoteHold(acc *Account, h KongGuardHold, rev int64) {
	if acc.Extra == nil {
		acc.Extra = map[string]any{}
	}
	var raw map[string]any
	if b, err := json.Marshal(h); err == nil {
		_ = json.Unmarshal(b, &raw)
	}
	acc.Extra["kong_downgrade_guard_hold"], acc.Extra["kong_schedulable_rev"] = raw, float64(rev)
	acc.Schedulable = false
}

// updateHeld 改这一次持有记录，写成之后把改动并进本轮快照。持有记录已经不是这一次、或版本变了时返回 false。
func (g *KongDowngradeGuard) updateHeld(ctx context.Context, id int64, op string, rev int64, patch map[string]any) (bool, error) {
	ok, err := g.store.UpdateHold(ctx, id, op, rev, patch)
	if !ok || err != nil {
		return false, err
	}
	if acc := g.snapshot[id]; acc != nil {
		if raw, isMap := acc.Extra["kong_downgrade_guard_hold"].(map[string]any); isMap && raw["op"] == op {
			var p map[string]any
			if b, err := json.Marshal(patch); err == nil {
				_ = json.Unmarshal(b, &p)
			}
			for k, v := range p {
				raw[k] = v
			}
		}
	}
	return true, nil
}

// kongGuardLunaPatch 把一次持有转成确认降档。
func kongGuardLunaPatch(testID string) map[string]any {
	return map[string]any{"stage": KongGuardStageConfirmed, "evidence": "fingerprint_luna", "fp_test_id": testID, "next_fp_at": nil, "next_test_at": nil}
}

// restrictHitBefore 从库里读 at 之前 20 分钟的用量行，判断是否命中判据；只看 from 之后开始的请求。停用可能是几小时前的事、中间也可能重启过，
// 不用内存里的记录。
func (g *KongDowngradeGuard) restrictHitBefore(ctx context.Context, id int64, from, at time.Time) (*kongRestrictHit, error) {
	rows, err := g.store.ScanUsage(ctx, at.Add(-kongRestrictWindow), []int64{id}, kongGuardScanLimit)
	if err != nil {
		return nil, err
	}
	past := &kongGuardAcct{restrictFrom: from}
	for _, row := range rows {
		past.noteRestrictRow(row)
	}
	return past.restrictHitAt(at), nil
}

// restrictInsteadOfRelease 在指纹排除了降智、要撤销停用时调用：停用前 20 分钟命中过判据的，改为被限制、不打开；不能停的（移出了
// 服务分组、名额或剩余账号不够）照常撤销。返回 true 表示不要撤销：已经转入，或这一次查不清、结论留到下一轮再提交。只在 on 模式下
// 做：observe 不改变原来的撤销。
func (g *KongDowngradeGuard) restrictInsteadOfRelease(ctx context.Context, id int64, res kongGuardResult, now time.Time) bool {
	if g.cfg.RestrictMode != KongGuardModeOn {
		return false
	}
	acc, job := g.snapshot[id], res.job
	if acc == nil || !g.restored {
		g.redo[id] = res // 账号此刻不在快照里，或上一次写库的结果不明、名额要重新核实
		return true
	}
	h := kongGuardHoldFromExtra(acc.Extra)
	if h == nil || h.Op != job.op || h.Stage != KongGuardStageSuspect || h.HeldAt.IsZero() {
		return false
	}
	var from time.Time
	if h.WatchedFrom != nil {
		from = *h.WatchedFrom
	}
	hit, err := g.restrictHitBefore(ctx, id, from, h.HeldAt)
	if err != nil {
		slog.Warn("kong downgrade guard: 读停用前的用量失败，下一轮再看", "account_id", id, "error", err)
		g.redo[id] = res
		return true
	}
	if hit == nil {
		return false
	}
	if reason := g.restrictRefuse(id); reason != "" {
		g.noteRestrictHit(id, hit, reason, h.Pct24h, now)
		return false
	}
	quiet := g.acct(id).restrictQuiet(now)
	ok, err := g.updateHeld(ctx, id, job.op, job.rev, map[string]any{"stage": KongGuardStageRestricted, "evidence": kongRestrictHeldEvidence,
		"quiet_hours": int(quiet / time.Hour), "next_test_at": h.HeldAt.Add(quiet).UTC(), "next_fp_at": nil})
	if err != nil {
		slog.Error("kong downgrade guard: 转入被限制失败，下一轮再写", "account_id", id, "error", err)
		g.restored = false
		g.redo[id] = res
		return true
	}
	if ok {
		detail := hit.detail()
		detail["after_suspect"], detail["pct_24h"] = true, h.Pct24h
		g.event(KongGuardEvent{AccountID: id, Op: job.op, Kind: KongGuardEventRestrictHit, Detail: detail})
		slog.Warn("kong downgrade guard: 指纹正常，但停用前输出已憋到最后才返回，转为被上游限制、继续静置", "account_id", id, "op", job.op)
	}
	return true
}

// restrictTest 跑一轮复测：对这个账号跑 3 次指纹测试，看每份回答的正文是不是憋到最后才返回。3 次都跑完、每份回答都完整、指纹正常、没有一份憋住
// 才算恢复；出现别的结论就不再往下测。测出降到 luna 档时交给降智处理。
func (g *KongDowngradeGuard) restrictTest(job kongGuardJob) kongRestrictOutcome {
	ctx, cancel := context.WithTimeout(g.ctx, kongGuardFPBudget)
	defer cancel()
	out := kongRestrictOutcome{Verdict: kongRestrictNormal}
	for i := 0; i < kongRestrictTests && out.Verdict == kongRestrictNormal; i++ {
		if i > 0 && g.heldAs(job.accountID, job.op) != KongGuardStageRestricted {
			return kongRestrictOutcome{Verdict: kongRestrictNotStarted} // 测的时候有人动过开关，或账号改成了停用
		}
		run, err := g.fper.Begin(ctx, job.accountID, g.cfg.ProbeModel)
		if err != nil {
			if i == 0 && errors.Is(err, ErrKongFingerprintBusy) {
				return kongRestrictOutcome{Verdict: kongRestrictNotStarted}
			}
			out.Verdict = kongRestrictInconclusive
			out.Detail = append(out.Detail, map[string]any{"error": err.Error()})
			break
		}
		result, testID, bank, err := run.Run(ctx)
		out.TestID = testID
		d := map[string]any{"test_id": testID}
		fp := kongGuardFPInconclusive
		if err != nil {
			d["error"] = err.Error()
		} else {
			fp = kongGuardClassify(result, g.cfg.ProbeModel, bank)
			d["execution"], d["end_reason"], d["decided"] = result.Execution, result.EndReason, result.Decided
		}
		held := false
		var timings [][2]int
		parts := run.Parts()
		for _, p := range parts {
			if p.Valid && p.TextFirstMs != nil && p.LatencyMs > 0 {
				timings = append(timings, [2]int{*p.TextFirstMs, p.LatencyMs})
				held = held || kongRestrictIsHeld(int64(*p.TextFirstMs), int64(p.LatencyMs))
			}
		}
		d["fingerprint"], d["timings_ms"] = fp, timings
		out.Detail = append(out.Detail, d)
		switch {
		case fp == kongGuardFPLuna:
			out.Verdict = kongRestrictLuna
		case held:
			out.Verdict = kongRestrictHeld
		case fp != kongGuardFPNormal || len(timings) == 0 || len(timings) < len(parts):
			out.Verdict = kongRestrictInconclusive
		}
	}
	return out
}

// onRestrictTest 记下一轮复测的结论并提交。
func (g *KongDowngradeGuard) onRestrictTest(res kongGuardResult) {
	id, job, out := res.job.accountID, res.job, res.restrict
	if out.Verdict == kongRestrictNotStarted {
		return // 有人正在测这个账号，或这次停用已经结束
	}
	detail := map[string]any{"verdict": out.Verdict, "tests": out.Detail}
	if acc := g.snapshot[id]; acc != nil {
		if h := kongGuardHoldFromExtra(acc.Extra); h != nil && h.Op == job.op {
			detail["pct_24h"] = h.Pct24h // 出事时的用量
		}
	}
	g.event(KongGuardEvent{AccountID: id, Op: job.op, Kind: KongGuardEventRestrictTest, Detail: detail})
	slog.Warn("kong downgrade guard: 被限制账号的复测结束", "account_id", id, "op", job.op, "verdict", out.Verdict)
	if g.cfg.Mode == KongGuardModeOn {
		g.settleRestrict(res)
	}
}

// settleRestrict 按库里的现状提交一轮复测的结论；读写失败就留到下一轮再来。持有记录已经不是这一次、或版本变了的（有人动过开关，
// 或上一次其实写成了）不再处理。
func (g *KongDowngradeGuard) settleRestrict(res kongGuardResult) {
	id, job, out := res.job.accountID, res.job, res.restrict
	ctx, cancel := g.dbCtx()
	defer cancel()
	acc, err := g.accounts.GetByID(ctx, id)
	if err != nil {
		if !errors.Is(err, ErrAccountNotFound) {
			g.redo[id] = res
		}
		return
	}
	h := kongGuardHoldFromExtra(acc.Extra)
	if h == nil || h.Op != job.op || kongGuardRevOf(acc.Extra) != job.rev {
		return
	}
	patch := map[string]any{"fp_test_id": out.TestID}
	switch out.Verdict {
	case kongRestrictNormal:
		g.releaseRestricted(ctx, res, h)
		return
	case kongRestrictLuna:
		patch = kongGuardLunaPatch(out.TestID)
		slog.Warn("kong downgrade guard: 被限制的账号确认降档，保持关闭，交人处理", "account_id", id, "op", job.op, "test_id", out.TestID)
	case kongRestrictHeld:
		patch["next_test_at"], patch["inconclusive"] = res.endedAt.Add(kongRestrictRetest).UTC(), 0
	default:
		if res.rounds == 0 {
			res.rounds = h.Inconclusive + 1 // 重写时不再加
		}
		n, wait := res.rounds, kongRestrictRetry
		if n >= kongRestrictRetryMax {
			wait = kongRestrictRetest
			slog.Warn("kong downgrade guard: 被限制的账号连续几轮复测没有结论", "account_id", id, "op", job.op, "rounds", n)
		}
		patch["next_test_at"], patch["inconclusive"] = res.endedAt.Add(wait).UTC(), n
	}
	if _, err := g.updateHeld(ctx, id, job.op, job.rev, patch); err != nil {
		slog.Error("kong downgrade guard: 写入复测结论失败，下一轮再写", "account_id", id, "error", err)
		g.redo[id] = res
	}
}

// releaseRestricted 接回复测已恢复的账号：打开调度，24 小时内按重度限速（会话与并发减半）。减半先于写库发布：提交之后调度器可能
// 马上放号。写库结果不明时先留着，下一轮按事件核实（restoreRestrict）再接着提交。
func (g *KongDowngradeGuard) releaseRestricted(ctx context.Context, res kongGuardResult, h *KongGuardHold) {
	id, job, now := res.job.accountID, res.job, g.now()
	a := g.acct(id)
	before, until := a.recoverUntil, now.Add(kongRestrictRecover).UTC()
	a.recoverUntil = until
	g.publishRecovering(now)
	ok, err := g.store.ReleaseRestricted(ctx, id, job.op, job.rev, KongGuardEvent{AccountID: id, Op: job.op, Kind: KongGuardEventRestrictRelease,
		Detail: map[string]any{"recover_until": until, "quiet_hours": h.QuietHours, "held_at": h.HeldAt.UTC(), "pct_24h": h.Pct24h}})
	if err != nil {
		slog.Error("kong downgrade guard: 接回被限制的账号失败，下一轮再写", "account_id", id, "error", err)
		g.restored = false
		g.redo[id] = res
		return
	}
	if !ok {
		a.recoverUntil = before
		g.publishRecovering(now)
		return
	}
	a.knownOp, a.lastRev = "", job.rev+1
	a.restrictForget(now)
	a.restrictReleased, a.restrictLastQuiet = now, time.Duration(h.QuietHours)*time.Hour
	g.sync(id)
	slog.Warn("kong downgrade guard: 账号复测已恢复，减半接回", "account_id", id, "op", job.op, "recover_until", until)
}
