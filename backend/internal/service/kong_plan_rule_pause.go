package service

import (
	"context"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// 计划规则暂停的账号只作兜底（工作区 DESIGN-work-reserve.md 第 3.5 节）。
//
// 边车按计划规则把账号的快照条目标成 paused、paused_by 为 rule（例如用户日常要用的账号到了预留线）。两轮排序本来就把
// 暂停的条目排进计划暂停段、别的都接不住才用；这里补上已经绑在它上面的会话：
//   - 粘性会话复用绑定前，此刻有正常账号能接就不复用，按入层换号同一套做法记下旧账号、落到正常选号，最终准入后把绑定
//     条件替换到新账号；没有正常账号能接时照常复用。
//   - 长连接的后续轮次：不是接着上一轮工具输出的新一轮、此刻有正常账号能接时，以“请重连”关闭；客户端重连后的首轮按正常
//     选号执行，即使又落回这个账号也让它跑。接着工具输出的轮次与正在执行的请求不动。
// 热度暂停与其他来由的暂停不在这里处理。

// KongPlanPausedByRule 是快照条目 paused_by 的取值：计划规则暂停。
const KongPlanPausedByRule = "rule"

func kongPlanRulePaused(e KongPlanEntry) bool {
	return e.Paused && e.PausedBy == KongPlanPausedByRule
}

// kongPlanHasNormalCandidate 报告分组里除 exclude 之外，此刻有没有不在计划暂停段、能接新会话的账号：OpenAI OAuth、可服务、
// 定层为第一层或 credits 层、条目不暂停（含热度暂停）、生效会话上限有余量（不限时不看）、并发未满；启用批量负载时另要负载率
// 不到 100%（在途加排队除以负载因子，同选号）。不看模型与请求能力（同组账号一致），是选号资格的近似；负载或会话数读不到时按接不住算，宁可不换号。
func (s *OpenAIGatewayService) kongPlanHasNormalCandidate(ctx context.Context, rt *kongPlanRuntime, groupID *int64, exclude int64, now time.Time) bool {
	accounts, err := s.listSchedulableAccountsSinglePlatform(ctx, groupID, PlatformOpenAI)
	if err != nil {
		return false
	}
	type cand struct {
		acc        *Account
		concurrent int
		sessions   int
	}
	cands := make([]cand, 0, len(accounts))
	for i := range accounts {
		a := &accounts[i]
		if a.ID == exclude || !a.IsOpenAIOAuth() || !rt.serviceable(ctx, a, now) || kongPersistentVetoed(ctx, a) {
			continue
		}
		res := rt.tier(ctx, a, now)
		if (res.Layer != kongPlanLayerSubscription && res.Layer != kongPlanLayerCredits) || res.Entry.Paused {
			continue
		}
		c, sess := kongEffectiveLimits(a.ID, a.Concurrency, a.GetMaxSessions())
		cands = append(cands, cand{acc: a, concurrent: c, sessions: sess})
	}
	if len(cands) == 0 {
		return false
	}
	loadReq := make([]AccountWithConcurrency, 0, len(cands))
	sessionIDs := make([]int64, 0, len(cands))
	idle := make(map[int64]time.Duration, len(cands))
	for _, c := range cands {
		loadReq = append(loadReq, AccountWithConcurrency{ID: c.acc.ID, MaxConcurrency: c.concurrent})
		if c.sessions > 0 {
			sessionIDs = append(sessionIDs, c.acc.ID)
			idle[c.acc.ID] = kongSessionIdleTimeout(c.acc)
		}
	}
	loads, err := s.KongPlanLoads(ctx, loadReq)
	if err != nil {
		return false
	}
	var counts map[int64]int
	if len(sessionIDs) > 0 {
		if counts, err = s.KongPlanSessions(ctx, sessionIDs, idle); err != nil {
			counts = nil
		}
	}
	for _, c := range cands {
		l := loads[c.acc.ID]
		if l == nil || (c.concurrent > 0 && l.CurrentConcurrency >= c.concurrent) ||
			(s.schedulingConfig().LoadBatchEnabled && (l.CurrentConcurrency+l.WaitingCount)*100/kongLoadFactorWith(c.acc, c.concurrent) >= 100) {
			continue
		}
		if c.sessions > 0 {
			n, ok := counts[c.acc.ID]
			if !ok || n >= c.sessions {
				continue
			}
		}
		return true
	}
	return false
}

// kongPlanLeaveRulePaused 报告绑定的账号此刻被计划规则暂停、且有正常账号能接：调用方不复用这份绑定。
func (s *OpenAIGatewayService) kongPlanLeaveRulePaused(ctx context.Context, rt *kongPlanRuntime, groupID *int64, res kongPlanTierResult, now time.Time) bool {
	return kongPlanRulePaused(res.Entry) && s.kongPlanHasNormalCandidate(ctx, rt, groupID, res.Entry.ID, now)
}

// kongPlanWSTurnContinues 报告长连接这一轮是不是接着上一轮的工具输出（输入里有 *_output 项）：这种轮次依赖上一轮的响应，
// 必须留在原账号。按零拷贝的视图读，不复制整段输入。
func kongPlanWSTurnContinues(payload []byte) bool {
	continues := false
	gjson.Get(openAIWSPayloadStringView(payload), "input").ForEach(func(_, item gjson.Result) bool {
		if strings.HasSuffix(item.Get("type").String(), "_output") {
			continues = true
			return false
		}
		return true
	})
	return continues
}

// KongPlanWSRuleTurnAllowed 是长连接后续轮次对计划规则暂停的复核：连接上的账号此刻被计划规则暂停，这一轮不是接着上一轮
// 工具输出的，并且分组里有正常账号能接时返回 false，调用方以“请重连”关闭。首轮（建连时刚选的号）总是放行。
func (s *OpenAIGatewayService) KongPlanWSRuleTurnAllowed(ctx context.Context, groupID *int64, account *Account, turn int, payload []byte) bool {
	if turn <= 1 || account == nil || !account.IsOpenAIOAuth() {
		return true
	}
	rt, now, ok := kongPlanActive()
	if !ok || rt.store == nil {
		return true
	}
	// 先只看所用输入里这个账号的条目：没被计划规则暂停的（绝大多数轮次）不读账号、不看输入
	st := rt.store.current()
	if e := st.entryFor(account.ID, st.inUse(now)); e == nil || !kongPlanRulePaused(*e) || kongPlanWSTurnContinues(payload) {
		return true
	}
	current, err := s.kongPlanAccount(ctx, account.ID)
	if err != nil {
		current = account
	}
	turnCtx := KongWithPersistentRequest(ctx, payload)
	return !s.kongPlanLeaveRulePaused(turnCtx, rt, groupID, rt.tier(turnCtx, current, now), now)
}
