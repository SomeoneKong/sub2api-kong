//go:build unit

package service

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 共用用例 testdata/kong_plan/tilt_cases.json 由推演内核也跑一遍，两边公式不能各改各的。
type kongTiltFixture struct {
	Need []struct {
		Name   string `json:"name"`
		Plan   string `json:"plan"`
		Window *struct {
			Used     float64 `json:"used"`
			ResetInH float64 `json:"reset_in_h"`
		} `json:"window"`
		Inactive  bool     `json:"inactive"`
		SubEndInH *float64 `json:"sub_end_in_h"`
		Threshold float64  `json:"threshold"`
		Stale     bool     `json:"stale"`
		Want      struct {
			Need  *float64 `json:"need"`
			Grace bool     `json:"grace"`
		} `json:"want"`
	} `json:"need"`
	Draw []struct {
		Name     string  `json:"name"`
		Strength float64 `json:"strength"`
		MaxBoost float64 `json:"max_boost"`
		Accounts []struct {
			Need   *float64 `json:"need"`
			Grace  bool     `json:"grace"`
			Factor *float64 `json:"factor"`
		} `json:"accounts"`
		Want struct {
			Median *float64  `json:"median"`
			Tilt   []float64 `json:"tilt"`
		} `json:"want"`
	} `json:"draw"`
}

func kongTiltHours(h float64) time.Duration { return time.Duration(h * float64(time.Hour)) }

func TestKongTiltSharedCases(t *testing.T) {
	raw, err := os.ReadFile("testdata/kong_plan/tilt_cases.json")
	require.NoError(t, err)
	var fx kongTiltFixture
	require.NoError(t, json.Unmarshal(raw, &fx))
	require.NotEmpty(t, fx.Need)
	require.NotEmpty(t, fx.Draw)
	now := kongPaceT0
	for _, c := range fx.Need {
		t.Run(c.Name, func(t *testing.T) {
			var st *kongPaceAccountState
			if c.Window != nil || c.Inactive {
				st = &kongPaceAccountState{Inactive: c.Inactive}
				if w := c.Window; w != nil {
					st.HasWindow, st.WindowMinutes, st.MaxUsed, st.ResetAt = true, 10080, w.Used, now.Add(kongTiltHours(w.ResetInH))
				}
			}
			var end *time.Time
			if c.SubEndInH != nil {
				e := now.Add(kongTiltHours(*c.SubEndInH))
				end = &e
			}
			plan := c.Plan
			if plan == "" {
				plan = "pro"
			}
			need, grace := kongTiltNeed(st, plan, end, c.Threshold, c.Stale, now)
			require.Equal(t, c.Want.Grace, grace)
			want := 0.0
			if c.Want.Need != nil {
				want = *c.Want.Need
			}
			require.InDelta(t, want, need, 1e-9)
		})
	}
	for _, c := range fx.Draw {
		t.Run(c.Name, func(t *testing.T) {
			r := &KongTiltRules{Strength: c.Strength, MaxBoost: c.MaxBoost}
			views, idx := make([]kongPaceAccountView, len(c.Accounts)), make([]int, len(c.Accounts))
			for i, a := range c.Accounts {
				u := &kongTiltUse{Grace: a.Grace, Factor: 1}
				if a.Need != nil {
					u.Need = *a.Need
				}
				if a.Factor != nil {
					u.Factor = *a.Factor
				}
				views[i], idx[i] = kongPaceAccountView{Weight: 2, tiltUse: u}, i
			}
			kongTiltApply(idx, views, r)
			require.Len(t, c.Want.Tilt, len(views))
			median := 0.0
			if c.Want.Median != nil {
				median = *c.Want.Median
			}
			for i, want := range c.Want.Tilt {
				require.InDelta(t, want, views[i].Tilt.Tilt, 1e-9, "第 %d 个", i)
				require.InDelta(t, 2*want, views[i].Weight, 1e-9)
				require.InDelta(t, median, views[i].Tilt.Median, 1e-9)
			}
		})
	}
}

const kongTiltTestRules = `"gateway_rules":{"tilt":{"strength":2,"max_boost":5,"soft_line_percent":{"6h":{"start":8,"full":13},"24h":{"start":20,"full":30}}}}`

func TestKongTiltContract(t *testing.T) {
	body := func(rules, entry string) string {
		return `{"generation":1,"seq":1,"plan_version":1,"cycle_id":"c","fallback":[],"snapshot":{"expires_at":"2026-10-02T13:00:00+08:00","accounts":[{"id":1,"tier":"normal"` +
			entry + `}]}` + rules + `}`
	}
	req, err := ParseKongPlanDispatch(strings.NewReader(body(","+kongTiltTestRules, `,"tilt":{"factor":0.25,"until":"2026-10-03T00:00:00+08:00"}`)))
	require.NoError(t, err)
	require.Equal(t, &KongTiltRules{Strength: 2, MaxBoost: 5, SoftLine: KongPaceSoftLines{H6: KongPaceSoftLine{8, 13}, H24: KongPaceSoftLine{20, 30}}}, req.GatewayRules.Tilt)
	e := req.Snapshot.Accounts[0].Tilt
	require.Equal(t, 0.25, e.Factor)
	require.Equal(t, 0.25, e.factorAt(e.Until.Add(-time.Second)))
	require.Equal(t, 1.0, e.factorAt(*e.Until), "到截止就失效")
	require.Equal(t, 1.0, (*KongPlanTilt)(nil).factorAt(time.Now()))

	plain, err := ParseKongPlanDispatch(strings.NewReader(body("", "")))
	require.NoError(t, err)
	out, err := json.Marshal(plain.Snapshot)
	require.NoError(t, err)
	require.NotContains(t, string(out), "tilt", "没写时不写出，内容指纹与不认这个字段的版本相同")

	// 规则与倍数都进内容指纹；存下、重新载入之后原样读回。
	repo := newKongPlanFakeRepo()
	store, clock := newKongPlanTestStore(t, repo)
	clock.t = time.Date(2026, 10, 2, 4, 0, 0, 0, time.UTC)
	stored, err := store.PutDispatch(context.Background(), req)
	require.NoError(t, err)
	for _, other := range []string{
		body(","+strings.Replace(kongTiltTestRules, `"strength":2`, `"strength":1`, 1), `,"tilt":{"factor":0.25,"until":"2026-10-03T00:00:00+08:00"}`),
		body(","+kongTiltTestRules, `,"tilt":{"factor":0.5,"until":"2026-10-03T00:00:00+08:00"}`),
		body(","+kongTiltTestRules, ""),
	} {
		_, err = store.PutDispatch(context.Background(), mustParseKongPlanDispatch(t, other))
		requireKongPlanErr(t, err, 409, "KONG_PLAN_SEQ_CONFLICT")
	}
	same := mustParseKongPlanDispatch(t, body(","+kongTiltTestRules, `,"tilt":{"factor":0.25,"until":"2026-10-02T16:00:00Z"}`))
	require.Equal(t, req.SHA256, same.SHA256, "同一时刻换个时区写，指纹相同")
	reloaded, _ := newKongPlanTestStore(t, repo)
	got := reloaded.current().dispatch
	require.NotNil(t, stored)
	require.Equal(t, req.SHA256, got.SHA256)
	require.Equal(t, req.GatewayRules.Tilt, got.GatewayRules.Tilt)
	require.Equal(t, 0.25, got.Snapshot.Accounts[0].Tilt.Factor)
	require.True(t, e.Until.Equal(*got.Snapshot.Accounts[0].Tilt.Until))

	rule := func(s string) string {
		return `,"gateway_rules":{"tilt":` + s + `}`
	}
	const lines = `"soft_line_percent":{"6h":{"start":8,"full":13},"24h":{"start":20,"full":30}}`
	for name, b := range map[string]string{
		"力度缺":     body(rule(`{"max_boost":5,`+lines+`}`), ""),
		"力度超范围":   body(rule(`{"strength":4.1,"max_boost":5,`+lines+`}`), ""),
		"上限小于 1":  body(rule(`{"strength":2,"max_boost":0.9,`+lines+`}`), ""),
		"没有让位线":   body(rule(`{"strength":2,"max_boost":5}`), ""),
		"让位线缺窗口":  body(rule(`{"strength":2,"max_boost":5,"soft_line_percent":{"24h":{"start":20,"full":30}}}`), ""),
		"让位线起止相同": body(rule(`{"strength":2,"max_boost":5,"soft_line_percent":{"6h":{"start":8,"full":8},"24h":{"start":20,"full":30}}}`), ""),
		"不认识的字段":  body(rule(`{"strength":2,"max_boost":5,"gap":1,`+lines+`}`), ""),
		"倍数缺":     body("", `,"tilt":{"until":null}`),
		"倍数太小":    body("", `,"tilt":{"factor":0.05}`),
		"倍数太大":    body("", `,"tilt":{"factor":11}`),
		"截止不是时间":  body("", `,"tilt":{"factor":2,"until":"明天"}`),
		"兜底带倍数":   strings.Replace(body("", ""), `"fallback":[]`, `"fallback":[{"id":1,"tier":"normal","tilt":{"factor":2}}]`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseKongPlanDispatch(strings.NewReader(b))
			require.Error(t, err)
		})
	}
}

// 从选号入口走到决策记录：规则与账号倍数来自发布，让位线换成规则里的，权重按所需速度；没有规则时还是进度差。
func TestKongTiltSelection(t *testing.T) {
	th := newKongPlanTierHarness(t)
	accounts := []Account{th.selAccount(1, 1, 8, 10), th.selAccount(2, 1, 8, 10), th.selAccount(3, 1, 8, 10), th.selAccount(4, 1, 8, 10)}
	ptrs := make([]*Account, len(accounts))
	for i := range accounts {
		ptrs[i] = &accounts[i]
		st := kongPaceAccountState{Plan: "pro", HasWindow: true, WindowMinutes: 10080, MaxUsed: 10, ResetAt: th.reset, WindowSeq: 4}
		switch accounts[i].ID {
		case 1: // 剩 89、48 小时后重置，比别的急一倍
		case 4: // 近 24 小时用了 25%：规则的让位线 20/30 起罚，节奏配置的 40/80 不罚
			st.Rises = []kongPaceRise{{At: th.now.Add(-10 * time.Hour), Points: 25}}
			fallthrough
		default:
			st.ResetAt = th.reset.Add(48 * time.Hour)
			accounts[i].Extra["codex_7d_reset_at"] = st.ResetAt.UTC().Format(time.RFC3339)
		}
		th.setPace(accounts[i].ID, st)
	}
	p, _, _ := kongPaceTestComponent(t, nil, kongPaceTestYAML)
	p.factsTick()
	cfg := p.active.Load()
	require.NotNil(t, cfg)
	th.pace.active.Store(cfg)
	th.pace.now = func() time.Time { return th.now }
	svc := &OpenAIGatewayService{kongPace: th.pace}
	until := th.now.Add(time.Hour).UTC().Format(time.RFC3339)

	choose := func(rules, tilt3 string) map[int64]kongPaceAccountView {
		kongPlanTierSeq++
		req, err := ParseKongPlanDispatch(strings.NewReader(`{"generation":1,"seq":` + strconv.FormatInt(kongPlanTierSeq, 10) + `,"plan_version":1,"cycle_id":"c","fallback":[],
			"snapshot":{"expires_at":"` + until + `","accounts":[{"id":1,"tier":"normal"},{"id":2,"tier":"normal"},{"id":3,"tier":"normal"` + tilt3 + `},{"id":4,"tier":"normal"}]}` + rules + `}`))
		require.NoError(t, err)
		_, err = th.store.PutDispatch(context.Background(), req)
		require.NoError(t, err)
		d := svc.kongPaceBegin(context.Background(), nil, "h", "gpt", false)
		plan := svc.kongPlanBegin(context.Background(), ptrs, nil, d)
		plan.sequenceLoads(d.reorder(plan.preferRoomLoads(nil, kongPaceAvailable(ptrs...)), openAILegacyUpstreamRateOrder{}))
		out := map[int64]kongPaceAccountView{}
		for _, v := range d.rounds[0].Candidates {
			out[v.AccountID] = v
		}
		require.Equal(t, rules != "", strings.Contains(string(d.rec.Config), `"tilt":{"strength":2`), "决策记录的参数带上规则")
		return out
	}

	got := choose(","+kongTiltTestRules, `,"tilt":{"factor":0.5,"until":"`+until+`"}`)
	require.InDelta(t, 4, got[1].Tilt.Tilt, 0.01, "所需速度是中位数的两倍，力度 2")
	require.InDelta(t, 1, got[2].Tilt.Tilt, 0.01)
	require.InDelta(t, 0.5, got[3].Tilt.Tilt, 0.01, "账号倍数")
	require.InDelta(t, 8, got[1].Weight/got[3].Weight, 0.05)
	require.InDelta(t, 10, got[4].Q, 1e-9, "让位线 20/30：25% 罚一半")
	require.InDelta(t, 2, got[2].Weight/got[4].Weight, 0.02)
	var sum float64
	for _, v := range got {
		sum += v.FirstChoice
	}
	require.InDelta(t, 1, sum, 1e-9)

	// 让位线也用在状态发布与周期日志里；确认时改判为 credits 的账号不再带倾斜输入。
	require.Equal(t, 30.0, th.pace.displayConfig(cfg, th.now).Plans["pro"].SoftLine.H24.Full)
	retiered := &kongPlanSelection{facts: map[int64]kongPlanFacts{
		1: {Tier: kongPlanTierResult{Layer: kongPlanLayerSubscription}, Tilt: &kongTiltUse{Need: 1, Factor: 2}},
		2: {Tier: kongPlanTierResult{Layer: kongPlanLayerCredits}, Tilt: &kongTiltUse{Need: 1, Factor: 2}}}}
	require.NotNil(t, retiered.tiltUse(1))
	require.Nil(t, retiered.tiltUse(2))

	plain := choose("", `,"tilt":{"factor":0.5,"until":"`+until+`"}`)
	require.Nil(t, plain[1].Tilt)
	require.Zero(t, plain[4].Q, "没有规则时用节奏配置的软线")
	require.InDelta(t, plain[2].Weight, plain[3].Weight, 1e-9, "没有规则时账号倍数不起作用")
	require.InDelta(t, math.Exp2((math.Min(plain[1].Gap, cfg.cfg.GapCapPP)-math.Min(plain[2].Gap, cfg.cfg.GapCapPP))/cfg.cfg.GapDoublingPP), plain[1].Weight/plain[2].Weight, 1e-9)
}

// 有倾斜规则时，到了让位线的尽快档账号不算通过准入，即使条目的准入线放得更宽。
func TestKongTiltStrictAdmit(t *testing.T) {
	f := kongPlanFacts{LoadKnown: true, PaceFull: true, Inc24: 31, Tier: kongPlanTierResult{Layer: kongPlanLayerSubscription,
		Entry: KongPlanEntry{Tier: KongPlanTierAsap, Active: true, AdmitBelow: &KongPlanAdmitBelow{H6: 56, H24: 90}}}}
	require.True(t, kongPlanAdmitted(&f))
	f.StrictAdmit = true
	require.False(t, kongPlanAdmitted(&f))
	f.PaceFull = false
	require.True(t, kongPlanAdmitted(&f))
}

// 从发布到尝试次序：尽快档账号近期消耗到了让位线，排到没到线的普通账号后面；撤掉规则又回到前面。
func TestKongTiltAsapYieldsInOrder(t *testing.T) {
	th := newKongPlanTierHarness(t)
	accounts := []Account{th.selAccount(1, 1, 8, 10), th.selAccount(2, 1, 8, 10)}
	ptrs := []*Account{&accounts[0], &accounts[1]}
	p, _, _ := kongPaceTestComponent(t, nil, kongPaceTestYAML)
	p.factsTick()
	th.pace.active.Store(p.active.Load())
	th.pace.now = func() time.Time { return th.now }
	svc := &OpenAIGatewayService{kongPace: th.pace}
	until := th.now.Add(time.Hour).UTC().Format(time.RFC3339)
	first := func(rules string, rise kongPaceRise) int64 {
		for id := int64(1); id <= 2; id++ {
			st := kongPaceAccountState{Plan: "pro", HasWindow: true, WindowMinutes: 10080, MaxUsed: 40, ResetAt: th.reset, WindowSeq: 4}
			if id == 1 {
				st.Rises = []kongPaceRise{rise}
			}
			th.setPace(id, st)
		}
		kongPlanTierSeq++
		_, err := th.store.PutDispatch(context.Background(), mustParseKongPlanDispatch(t, `{"generation":1,"seq":`+strconv.FormatInt(kongPlanTierSeq, 10)+`,"plan_version":1,"cycle_id":"c","fallback":[],
			"snapshot":{"expires_at":"`+until+`","accounts":[{"id":1,"tier":"asap","admit_below":{"6h":56,"24h":90}},{"id":2,"tier":"normal"}]}`+rules+`}`))
		require.NoError(t, err)
		d := svc.kongPaceBegin(context.Background(), nil, "h", "gpt", false)
		plan := svc.kongPlanBegin(context.Background(), ptrs, nil, d)
		seq := plan.sequenceLoads(d.reorder(plan.preferRoomLoads(nil, kongPaceAvailable(ptrs...)), openAILegacyUpstreamRateOrder{}))
		require.NotEmpty(t, seq)
		return seq[0].account.ID
	}
	for name, rise := range map[string]kongPaceRise{
		"近 24 小时到线": {At: th.now.Add(-10 * time.Hour), Points: 30},
		"近 6 小时到线":  {At: th.now.Add(-2 * time.Hour), Points: 13},
	} {
		require.Equal(t, int64(2), first(","+kongTiltTestRules, rise), name)
		require.Equal(t, int64(1), first("", rise), name+"，撤掉规则")
	}
	require.Equal(t, int64(1), first(","+kongTiltTestRules, kongPaceRise{At: th.now.Add(-10 * time.Hour), Points: 29}), "没到线")
}
