package service

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// 新会话按所需速度倾斜（fork 专有，设计见 DESIGN-openai-account-pace.md 第 2.7 节）：发布里有倾斜规则时，选号权重里的
// 进度差换成所需速度——剩余额度 ÷ 离截止还有多久——与同一次抽签里各账号的中位数之比；短时消耗的软线也改用规则里的。
// 没有规则、或计划输入不生效时，照旧按进度差。

const (
	kongTiltMaxStrength  = 4
	kongTiltMaxBoost     = 10
	kongTiltMinFactor    = 0.1
	kongTiltMaxFactor    = 10
	kongTiltMinRemaining = time.Hour
)

// KongTiltRules 是倾斜规则：Strength 是所需速度的差距放大多少（0 = 不按所需速度倾斜），MaxBoost 是最多加速到几倍，
// SoftLine 是让位线，对全部套餐生效，替代节奏配置里按套餐的软线。随整份发布替换，快照过期不影响它。
type KongTiltRules struct {
	Strength float64           `json:"strength"`
	MaxBoost float64           `json:"max_boost"`
	SoftLine KongPaceSoftLines `json:"soft_line_percent"`
}

// KongPlanTilt 是快照条目里的账号倍数：Until 之前在自动倾斜的基础上再乘 Factor；Until 为 nil 表示不限。
type KongPlanTilt struct {
	Factor float64    `json:"factor"`
	Until  *time.Time `json:"until"`
}

// factorAt 返回此刻生效的倍数，没有或已过截止时为 1。
func (t *KongPlanTilt) factorAt(now time.Time) float64 {
	if t == nil || (t.Until != nil && !now.Before(*t.Until)) {
		return 1
	}
	return t.Factor
}

type kongTiltSoftLineJSON struct {
	Start *float64 `json:"start"`
	Full  *float64 `json:"full"`
}

type kongTiltRulesJSON struct {
	Strength *float64 `json:"strength"`
	MaxBoost *float64 `json:"max_boost"`
	SoftLine *struct {
		H6  *kongTiltSoftLineJSON `json:"6h"`
		H24 *kongTiltSoftLineJSON `json:"24h"`
	} `json:"soft_line_percent"`
}

type kongPlanTiltJSON struct {
	Factor *float64 `json:"factor"`
	Until  *string  `json:"until"`
}

func kongTiltParseSoftLine(raw *kongTiltSoftLineJSON, field string) (KongPaceSoftLine, error) {
	if raw == nil || raw.Start == nil || raw.Full == nil || !(0 <= *raw.Start && *raw.Start < *raw.Full && *raw.Full <= 100) {
		return KongPaceSoftLine{}, kongPlanInvalid(field, field+" 必须有 start 与 full，且 0 ≤ start < full ≤ 100")
	}
	return KongPaceSoftLine{Start: kongPlanZero(*raw.Start), Full: *raw.Full}, nil
}

func kongTiltParseRules(raw *kongTiltRulesJSON) (*KongTiltRules, error) {
	if raw == nil {
		return nil, nil
	}
	const f = "gateway_rules.tilt"
	if raw.Strength == nil || !(*raw.Strength >= 0 && *raw.Strength <= kongTiltMaxStrength) {
		return nil, kongPlanInvalid(f+".strength", fmt.Sprintf("strength 的取值为 0..%d", kongTiltMaxStrength))
	}
	if raw.MaxBoost == nil || !(*raw.MaxBoost >= 1 && *raw.MaxBoost <= kongTiltMaxBoost) {
		return nil, kongPlanInvalid(f+".max_boost", fmt.Sprintf("max_boost 的取值为 1..%d", kongTiltMaxBoost))
	}
	if raw.SoftLine == nil {
		return nil, kongPlanInvalid(f+".soft_line_percent", "soft_line_percent 必填")
	}
	r := &KongTiltRules{Strength: kongPlanZero(*raw.Strength), MaxBoost: *raw.MaxBoost}
	var err error
	if r.SoftLine.H6, err = kongTiltParseSoftLine(raw.SoftLine.H6, f+".soft_line_percent.6h"); err != nil {
		return nil, err
	}
	if r.SoftLine.H24, err = kongTiltParseSoftLine(raw.SoftLine.H24, f+".soft_line_percent.24h"); err != nil {
		return nil, err
	}
	return r, nil
}

func kongTiltParseEntry(raw *kongPlanTiltJSON, field string) (*KongPlanTilt, error) {
	if raw == nil {
		return nil, nil
	}
	if raw.Factor == nil || !(*raw.Factor >= kongTiltMinFactor && *raw.Factor <= kongTiltMaxFactor) {
		return nil, kongPlanInvalid(field+".factor", fmt.Sprintf("factor 的取值为 %g..%d", kongTiltMinFactor, kongTiltMaxFactor))
	}
	t := &KongPlanTilt{Factor: *raw.Factor}
	var err error
	if t.Until, err = kongHotParseOptTime(raw.Until, field+".until"); err != nil {
		return nil, err
	}
	return t, nil
}

// tiltRules 返回此刻生效的倾斜规则；计划输入为现状调度、或发布里没有时为 nil。
func (st *kongPlanState) tiltRules(now time.Time) *KongTiltRules {
	if st == nil || st.dispatch == nil || st.dispatch.GatewayRules == nil || st.inUse(now) == KongPlanInUseLegacy {
		return nil
	}
	return st.dispatch.GatewayRules.Tilt
}

// withTilt 返回软线换成倾斜规则那一组的配置；没有规则时原样返回。
func (c *KongPaceConfig) withTilt(r *KongTiltRules) *KongPaceConfig {
	if c == nil || r == nil {
		return c
	}
	out := *c
	out.Plans = make(map[string]KongPacePlan, len(c.Plans))
	for name, p := range c.Plans {
		p.SoftLine = r.SoftLine
		out.Plans[name] = p
	}
	return &out
}

// kongTiltUse 是一个候选的倾斜输入。
type kongTiltUse struct {
	// Need 是所需速度（百分点/小时），0 表示没有有效值：没有读数、读数不属于当前窗口、已到停调阈值，或处在宽限期。
	Need float64
	// Grace 是订阅期末已过、还没降为免费版，周额度随时可能清零。
	Grace  bool
	Factor float64
}

// kongTiltNeed 求第一层账号的所需速度与是否在宽限期。threshold 是周额度的停调阈值（百分数）；stale 表示读数不属于
// 节奏状态里的当前窗口。没开窗的账号按现在开窗算。期末只认将来的：已过的期末由 grace 表达。
func kongTiltNeed(st *kongPaceAccountState, plan string, subscriptionExpiresAt *time.Time, threshold float64, stale bool, now time.Time) (float64, bool) {
	if subscriptionExpiresAt != nil && !subscriptionExpiresAt.After(now) && !strings.EqualFold(strings.TrimSpace(plan), "free") {
		return 0, true
	}
	if st == nil || stale || (!st.HasWindow && !st.Inactive) {
		return 0, false
	}
	used, deadline := 0.0, now.Add(kongPaceStandardWindow)
	if !st.Inactive && st.WindowMinutes > 0 {
		if st.ResetAt.After(now) {
			used, deadline = st.MaxUsed, st.ResetAt
		} else {
			deadline = now.Add(time.Duration(st.WindowMinutes) * time.Minute)
		}
	}
	if subscriptionExpiresAt != nil && subscriptionExpiresAt.After(now) && subscriptionExpiresAt.Before(deadline) {
		deadline = *subscriptionExpiresAt
	}
	left := threshold - used
	if left <= 0 {
		return 0, false
	}
	remaining := deadline.Sub(now)
	if remaining < kongTiltMinRemaining {
		remaining = kongTiltMinRemaining
	}
	return left / remaining.Hours(), false
}

// kongTiltMedian 是有效所需速度的中位数，偶数个时取中间偏小的；一个都没有时为 0。用中位数不用平均：剩得多又马上截止的
// 账号会把平均抬高很多倍，等于把别的账号一起压低。
func kongTiltMedian(needs []float64) float64 {
	if len(needs) == 0 {
		return 0
	}
	s := slices.Clone(needs)
	slices.Sort(s)
	return s[(len(s)-1)/2]
}

// kongTiltBoost 返回自动倾斜与乘上账号倍数之后的倾斜：自动 = min((需 ÷ 中位数) ^ 力度, 上限)，宽限期直接取上限，没有
// 有效速度、或力度为 0 时为 1；T = min(自动 × 倍数, 上限)。
func kongTiltBoost(u kongTiltUse, median float64, r *KongTiltRules) (auto, tilt float64) {
	auto = 1
	switch {
	case r.Strength == 0:
	case u.Grace:
		auto = r.MaxBoost
	case u.Need > 0 && median > 0:
		auto = math.Min(math.Pow(u.Need/median, r.Strength), r.MaxBoost)
	}
	return auto, math.Min(auto*u.Factor, r.MaxBoost)
}

// kongTiltApply 给同一次抽签里的账号（idx）写上倾斜并更新权重。views 的权重须已按进度差为 0 算好（规格与让位）。
func kongTiltApply(idx []int, views []kongPaceAccountView, r *KongTiltRules) {
	needs := make([]float64, 0, len(idx))
	for _, i := range idx {
		if u := views[i].tiltUse; u != nil && u.Need > 0 {
			needs = append(needs, u.Need)
		}
	}
	median := kongTiltMedian(needs)
	for _, i := range idx {
		v := &views[i]
		u := kongTiltUse{Factor: 1}
		if v.tiltUse != nil {
			u = *v.tiltUse
		}
		auto, tilt := kongTiltBoost(u, median, r)
		v.Tilt = &kongPaceTiltView{Need: u.Need, Median: median, Grace: u.Grace, Auto: auto, Factor: u.Factor, Tilt: tilt}
		v.Weight *= tilt
	}
}

// kongPaceTiltView 是决策记录里一个候选的倾斜明细。Median 是它所在那次抽签的中位数。
type kongPaceTiltView struct {
	Need   float64 `json:"need"`
	Median float64 `json:"median"`
	Grace  bool    `json:"grace,omitempty"`
	Auto   float64 `json:"auto"`
	Factor float64 `json:"factor"`
	Tilt   float64 `json:"tilt"`
}

// KongPlanTiltView 是 GET /accounts 里一个账号的倾斜输入：所需速度、是否在宽限期、此刻生效的账号倍数与它的截止。
// 自动倾斜取决于同一次抽签里有谁，不在账号级给出。
type KongPlanTiltView struct {
	Need   float64    `json:"need"`
	Grace  bool       `json:"grace"`
	Factor float64    `json:"factor"`
	Until  *time.Time `json:"until"`
}
