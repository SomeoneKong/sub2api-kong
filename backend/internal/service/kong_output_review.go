package service

import (
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// 输出审核的逐请求记录，设计见 DESIGN-openai-output-review-record.md。
//
// 上游对某些账号“先审后放”：全部输出（思考、正文、工具调用）等生成完、审完才一起放出来，没过审就断开。这里只记每次尝试的
// 事实——第一个输出到达的时刻、停止读取的时刻、怎么停的、上游给的审核结果——不下结论。成功的随用量行写入
// usage_logs.kong_request_features.review，没有用量行的失败尝试随错误日志写入 ops_error_logs.upstream_errors[].kong。
// 只覆盖透传账号的 /v1/responses HTTP 流。

const (
	kongReviewMaxLayers     = 8
	kongReviewMaxCategories = 12
	kongReviewNameMaxLen    = 64
	// KongRequestBlockedMessage 是没过审时上游的固定提示。只有确认过的固定提示才照存，别的可能引用了请求内容，只记长度。
	KongRequestBlockedMessage = "Request blocked."
	// KongStreamAttemptKind 是错误事件里标识这类记录的 kind。
	KongStreamAttemptKind = "stream_attempt"
)

// KongOutputReview 是一次尝试的记录。毫秒数都从 At 算起；没有记到的字段留空，不能当成 0。
type KongOutputReview struct {
	At int64 `json:"at"`
	// FirstOutput 是第一个输出事件（output_item.added 或任何 delta）到达的时刻。开头的 response.created 等早发晚发都不算：
	// 受审的账号上它们照样早到。
	FirstOutput *int `json:"fo,omitempty"`
	End         *int `json:"end,omitempty"`
	// Fin 是怎么停的：空为 response.completed；failed / incomplete / cancelled / error 为对应的终止事件；cut 为没等到终止事件。
	Fin string          `json:"fin,omitempty"`
	Mod *KongModeration `json:"mod,omitempty"`
}

// KongModeration 汇总一次尝试里全部 response.metadata 的审核结果。只有 N 时表示审过而没有命中。
type KongModeration struct {
	N    int                 `json:"n"`
	Gen  bool                `json:"gen,omitempty"`
	Hit  []KongModerationHit `json:"hit,omitempty"`
	More bool                `json:"more,omitempty"`
}

// KongModerationHit 是一层（部分/审核层）的拦截与命中分类。
type KongModerationHit struct {
	Layer      string   `json:"l"`
	Blocked    bool     `json:"b,omitempty"`
	Categories []string `json:"c,omitempty"`
}

// KongStreamAttempt 是没有用量行的失败尝试附在错误事件上的内容。
type KongStreamAttempt struct {
	SessionID string `json:"session_id,omitempty"`
	Model     string `json:"model,omitempty"`
	Effort    string `json:"effort,omitempty"`
	// BodyBytes 是发往上游的请求体字节数：失败的尝试没有 token 数，用它当上下文大小。
	BodyBytes int    `json:"body"`
	Code      string `json:"code,omitempty"`
	// MessageLen 是没有照存的上游提示的长度。
	MessageLen int               `json:"message_len,omitempty"`
	Review     *KongOutputReview `json:"review,omitempty"`
}

// kongReviewRecorder 记一次尝试，只在读流的那个 goroutine 里用。所有方法对 nil 接收者安全。
type kongReviewRecorder struct {
	start      time.Time
	eventsFrom int
	review     KongOutputReview
	code       string
	message    string
}

const (
	kongReviewRecorderKey = "kong_output_review_recorder"
	kongReviewAttemptsKey = "kong_output_review_attempts"
)

// kongStartOutputReview 在每次发往上游之前新建记录器，放进 gin context 供读流时取用。同时记下此刻错误事件清单有多长：这次尝试
// 自己的事件只会加在后面，前一次失败尝试的事件到这里为止。
func kongStartOutputReview(c *gin.Context) *kongReviewRecorder {
	now := time.Now()
	r := &kongReviewRecorder{start: now, review: KongOutputReview{At: now.UnixMilli()}}
	if c != nil {
		r.eventsFrom = len(kongOpsUpstreamErrors(c))
		if attempts := kongFailedAttempts(c); len(attempts) > 0 {
			if last := attempts[len(attempts)-1]; last.until < 0 {
				last.until = r.eventsFrom
			}
		}
		c.Set(kongReviewRecorderKey, r)
	}
	return r
}

func kongOpsUpstreamErrors(c *gin.Context) []*OpsUpstreamErrorEvent {
	v, _ := c.Get(OpsUpstreamErrorsKey)
	events, _ := v.([]*OpsUpstreamErrorEvent)
	return events
}

// kongFailedAttempt 是一次失败的尝试：单独成条时用的事件，和它自己的错误事件在清单里的范围（until 为负表示还没封口）。
type kongFailedAttempt struct {
	event       *OpsUpstreamErrorEvent
	from, until int
}

func kongFailedAttempts(c *gin.Context) []*kongFailedAttempt {
	v, _ := c.Get(kongReviewAttemptsKey)
	attempts, _ := v.([]*kongFailedAttempt)
	return attempts
}

func kongOutputReviewRecorder(c *gin.Context) *kongReviewRecorder {
	if c == nil {
		return nil
	}
	v, _ := c.Get(kongReviewRecorderKey)
	r, _ := v.(*kongReviewRecorder)
	return r
}

// observe 看一个上游事件。data 是上游的原文，eventType 以事件体里的 type 为准。
func (r *kongReviewRecorder) observe(data []byte, eventType string) {
	if r == nil {
		return
	}
	switch eventType {
	case "response.metadata", "codex.response.metadata":
		r.review.Mod = kongMergeModeration(r.review.Mod, data)
	case "response.completed", "response.done":
		r.terminal("")
	case "response.incomplete":
		r.terminal("incomplete")
	case "response.cancelled", "response.canceled":
		r.terminal("cancelled")
	case "response.failed", "error":
		r.terminal(strings.TrimPrefix(eventType, "response."))
		r.code, r.message = kongStreamFailure(data)
	case "response.output_item.added":
		r.firstOutput()
	default:
		if strings.HasSuffix(eventType, ".delta") && strings.HasPrefix(eventType, "response.") {
			r.firstOutput()
		}
	}
}

func (r *kongReviewRecorder) firstOutput() {
	if r.review.FirstOutput == nil {
		r.review.FirstOutput = r.elapsed()
	}
}

func (r *kongReviewRecorder) terminal(fin string) {
	r.review.Fin, r.review.End = fin, r.elapsed()
}

func (r *kongReviewRecorder) elapsed() *int {
	ms := int(time.Since(r.start).Milliseconds())
	return &ms
}

// snapshot 收尾并返回记录。没等到终止事件的，停止读取的时刻就是现在。
func (r *kongReviewRecorder) snapshot() *KongOutputReview {
	if r == nil {
		return nil
	}
	if r.review.End == nil {
		r.terminal("cut")
	}
	out := r.review
	return &out
}

// kongWithOutputReview 把成功尝试的记录并入用量行的请求特征。
func kongWithOutputReview(f *KongRequestFeatures, r *kongReviewRecorder) *KongRequestFeatures {
	review := r.snapshot()
	if review == nil {
		return f
	}
	out := KongRequestFeatures{}
	if f != nil {
		out = *f
	}
	out.Review = review
	return &out
}

// fail 记下一次以错误收尾、不会有用量行的尝试，写错误日志时由 KongMergeFailedStreams 并进去。
func (r *kongReviewRecorder) fail(c *gin.Context, account *Account, model string, effort *string, bodyBytes int) {
	if r == nil || c == nil {
		return
	}
	attempt := &KongStreamAttempt{SessionID: strings.ReplaceAll(ExtractClientSessionID(c), "\x00", ""), Model: kongReviewName(model), BodyBytes: bodyBytes, Review: r.snapshot()}
	if effort != nil {
		attempt.Effort = *effort
	}
	if r.code != "" {
		attempt.Code = kongReviewName(r.code)
	}
	// 状态码、提示、详情全空的事件会被日志清洗丢掉，所以没有可留的提示时写一句说明。
	ev := &OpsUpstreamErrorEvent{AtUnixMs: time.Now().UnixMilli(), Passthrough: true, Platform: PlatformOpenAI, Kind: KongStreamAttemptKind,
		Message: "stream attempt ended: " + r.review.Fin, Kong: attempt}
	if r.message == KongRequestBlockedMessage {
		ev.Message = r.message
	} else {
		attempt.MessageLen = utf8.RuneCountInString(r.message)
	}
	if account != nil {
		ev.AccountID, ev.AccountName = account.ID, account.Name
		ev.ProxyID, ev.ProxyName = opsUpstreamProxyID(account), opsUpstreamProxyName(account)
	}
	c.Set(kongReviewAttemptsKey, append(kongFailedAttempts(c), &kongFailedAttempt{event: ev, from: r.eventsFrom, until: -1}))
}

// KongFailedStream 是一次失败的流式尝试。Own 是现有流程已经给它登记的错误事件，没有为 nil；Event 是没有 Own 时单独成条用的。
type KongFailedStream struct {
	Own, Event *OpsUpstreamErrorEvent
}

// KongFailedStreams 返回这个请求里失败的流式尝试，按发出的次序。只在请求处理结束后、请求自己的 goroutine 里调用。
// 记录不直接放进现有的错误事件清单，那份清单参与“要不要记、算谁的错”的判断。
func KongFailedStreams(c *gin.Context) []KongFailedStream {
	if c == nil {
		return nil
	}
	attempts := kongFailedAttempts(c)
	if len(attempts) == 0 {
		return nil
	}
	events := kongOpsUpstreamErrors(c)
	out := make([]KongFailedStream, 0, len(attempts))
	for _, a := range attempts {
		until := a.until
		if until < 0 || until > len(events) {
			until = len(events)
		}
		f := KongFailedStream{Event: a.event}
		for k := a.from; k < until; k++ {
			if events[k] != nil && events[k].AccountID == a.event.AccountID {
				f.Own = events[k]
				break
			}
		}
		out = append(out, f)
	}
	return out
}

// KongMergeFailedStreams 把失败尝试的记录并进要写库的错误事件清单，返回新清单，不改动传入的事件。已有事件的并到那一条上（统计会数
// 清单的条数，一次尝试不能变成两条），没有的另加一条；已有事件按规则不记的，记录也不记。
func KongMergeFailedStreams(events []*OpsUpstreamErrorEvent, failed []KongFailedStream) []*OpsUpstreamErrorEvent {
	out := append([]*OpsUpstreamErrorEvent(nil), events...)
next:
	for _, f := range failed {
		if f.Own == nil {
			out = append(out, f.Event)
			continue
		}
		merged := *f.Own
		merged.Kong = f.Event.Kong
		for k, ev := range out {
			if ev == f.Own {
				out[k] = &merged
				continue next
			}
		}
		if !f.Own.SkipMonitoring {
			out = append(out, &merged)
		}
	}
	return out
}

// kongStreamFailure 取失败事件里的错误码与提示：response.failed 的在 response.error，裸 error 事件的在 error 或顶层。
func kongStreamFailure(data []byte) (code, message string) {
	for _, path := range []string{"response.error", "error"} {
		if e := gjson.GetBytes(data, path); e.IsObject() {
			return e.Get("code").String(), strings.TrimSpace(e.Get("message").String())
		}
	}
	return gjson.GetBytes(data, "code").String(), strings.TrimSpace(gjson.GetBytes(data, "message").String())
}

// kongMergeModeration 把一个审核事件并进汇总，只取层名、有没有拦截、命中的分类名。
func kongMergeModeration(m *KongModeration, data []byte) *KongModeration {
	root := gjson.GetBytes(data, "metadata.openai_chatgpt_moderation_metadata")
	if !root.IsObject() {
		return m
	}
	if m == nil {
		m = &KongModeration{}
	}
	m.N++
	root.ForEach(func(part, layers gjson.Result) bool {
		if !layers.IsObject() {
			return true
		}
		layers.ForEach(func(layer, result gjson.Result) bool {
			if part.Str == "generation" {
				m.Gen = true
			}
			blocked, categories := false, []string(nil)
			result.Get("outputs").ForEach(func(_, output gjson.Result) bool {
				blocked = blocked || output.Get("is_blocked").Bool()
				output.Get("results").ForEach(func(_, item gjson.Result) bool {
					item.Get("category_flags").ForEach(func(name, flagged gjson.Result) bool {
						if flagged.Bool() {
							if n := kongReviewName(name.Str); !slices.Contains(categories, n) {
								categories = append(categories, n)
							}
						}
						return len(categories) <= kongReviewMaxCategories // 多出一个就够判断截短了
					})
					return true
				})
				return true
			})
			if blocked || len(categories) > 0 {
				m.add(kongReviewName(part.Str+"/"+layer.Str), blocked, categories)
			}
			return true
		})
		return true
	})
	return m
}

func (m *KongModeration) add(layer string, blocked bool, categories []string) {
	var hit *KongModerationHit
	for i := range m.Hit {
		if m.Hit[i].Layer == layer {
			hit = &m.Hit[i]
			break
		}
	}
	if hit == nil {
		if len(m.Hit) >= kongReviewMaxLayers {
			m.More = true
			if !blocked { // 有拦截的层先留：挤掉一个没有拦截的
				return
			}
			for i := range m.Hit {
				if !m.Hit[i].Blocked {
					m.Hit[i] = KongModerationHit{Layer: layer}
					hit = &m.Hit[i]
					break
				}
			}
			if hit == nil {
				return
			}
		} else {
			m.Hit = append(m.Hit, KongModerationHit{Layer: layer})
			hit = &m.Hit[len(m.Hit)-1]
		}
	}
	hit.Blocked = hit.Blocked || blocked
	for _, name := range categories {
		if slices.Contains(hit.Categories, name) {
			continue
		}
		if len(hit.Categories) >= kongReviewMaxCategories {
			m.More = true
			return
		}
		hit.Categories = append(hit.Categories, name)
	}
}

// kongReviewName 只放行像标识符的名字，其余记成 "?"：上游的自由文本不进库。
func kongReviewName(s string) string {
	if s == "" || len(s) > kongReviewNameMaxLen {
		return "?"
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if (b < 'a' || b > 'z') && (b < 'A' || b > 'Z') && (b < '0' || b > '9') && b != '_' && b != '-' && b != '/' && b != '.' {
			return "?"
		}
	}
	return s
}
