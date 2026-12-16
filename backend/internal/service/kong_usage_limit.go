package service

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

// 额度用尽时给 Codex 客户端的回包：与上游账号 5 小时 / 每周额度用完时同一格式（error.type = usage_limit_reached）。
//
// Codex 对 HTTP 429、以及长连接里带 status 429 的错误事件，按 error.type 认出“用量已用完”：不重试，这一轮结束，显示
// resets_at 给出的恢复时刻。error.code 它只用来区分 spend_limit_reached，这里一律用网关已有的 USAGE_LIMIT_EXCEEDED：
// 运维错误日志据它把这些拒绝归为本地的业务限制（P3），具体是哪一种额度看 message。其他 429（如 rate_limit_exceeded）
// Codex 同样不重试，但只报“超过重试次数”，看不出是额度、也没有恢复时刻。
//
// 响应已经开始流式输出时（排队心跳先提交了响应头）不用这个回包：Codex 在流内的 response.failed 里不认这个类型，
// 照旧按原来的写法结束，Codex 重试；重试的请求不必排队时，会在开始输出之前被拒，拿到这里的 429。

const (
	// KongUsageLimitType 是 Codex 认作“用量已用完”的错误类型。
	KongUsageLimitType = "usage_limit_reached"
	// KongUsageLimitCode 是回包里的错误码。
	KongUsageLimitCode = "USAGE_LIMIT_EXCEEDED"
)

// KongUsageLimit 是一次额度用尽的拒绝。ResetsAt 为零值表示没有恢复时刻。
type KongUsageLimit struct {
	Message       string
	ResetsAt      time.Time
	WindowMinutes int
}

// KongUsageLimitFromError 认出额度类的拒绝：key 的总额度与 5 小时 / 日 / 7 天限额、用户按平台的日 / 周 / 月额度、订阅的
// 日 / 周 / 月限额、其他用途共用的放行额度。余额不足与其他计费错误不算，返回 false。
//
// 恢复时刻只取错误里已有的 window_resets_at（用户按平台额度与放行额度带着它）。key 限额与订阅限额的判限处不往错误里带窗口起点，
// 这两类不给恢复时刻，只给窗口长度。
func KongUsageLimitFromError(err error, now time.Time) (KongUsageLimit, bool) {
	if err == nil {
		return KongUsageLimit{}, false
	}
	var ul KongUsageLimit
	switch {
	case errors.Is(err, ErrAPIKeyQuotaExhausted):
	case errors.Is(err, ErrAPIKeyRateLimit5hExceeded):
		ul.WindowMinutes = int(RateLimitWindow5h / time.Minute)
	case errors.Is(err, ErrAPIKeyRateLimit1dExceeded):
		ul.WindowMinutes = int(RateLimitWindow1d / time.Minute)
	case errors.Is(err, ErrAPIKeyRateLimit7dExceeded):
		ul.WindowMinutes = int(RateLimitWindow7d / time.Minute)
	case errors.Is(err, ErrUserPlatformDailyQuotaExhausted), errors.Is(err, ErrDailyLimitExceeded):
		ul.WindowMinutes = 24 * 60
	case errors.Is(err, ErrUserPlatformWeeklyQuotaExhausted), errors.Is(err, ErrWeeklyLimitExceeded):
		ul.WindowMinutes = 7 * 24 * 60
	case errors.Is(err, ErrUserPlatformMonthlyQuotaExhausted), errors.Is(err, ErrMonthlyLimitExceeded):
		ul.WindowMinutes = 30 * 24 * 60 // 两种月额度都是 30 天滚动窗口
	case errors.Is(err, ErrKongDispatchExhausted), errors.Is(err, ErrKongDispatchPaused):
		// 放行额度没有固定窗口，恢复时刻是主会话预计的下次评估（kong_dispatch_budget.go）
	default:
		return KongUsageLimit{}, false
	}
	if appErr := infraerrors.FromError(err); appErr != nil {
		ul.Message = appErr.Message
		if t, parseErr := time.Parse(time.RFC3339, appErr.Metadata["window_resets_at"]); parseErr == nil && t.After(now) {
			// 已经过去的时刻（窗口刚过、计数还没跟上）不给。
			ul.ResetsAt = t
		}
	}
	if ul.Message == "" {
		ul.Message = "Usage limit reached."
	}
	return ul, true
}

// RetryAfterSeconds 是到恢复时刻的秒数，没有恢复时刻时为 0。
func (u KongUsageLimit) RetryAfterSeconds(now time.Time) int {
	if u.ResetsAt.IsZero() || !u.ResetsAt.After(now) {
		return 0
	}
	return int(math.Ceil(u.ResetsAt.Sub(now).Seconds()))
}

func (u KongUsageLimit) errorObject(now time.Time) map[string]any {
	obj := map[string]any{"type": KongUsageLimitType, "code": KongUsageLimitCode, "message": u.Message}
	if secs := u.RetryAfterSeconds(now); secs > 0 {
		obj["resets_at"] = u.ResetsAt.Unix()
		obj["resets_in_seconds"] = secs
	}
	if u.WindowMinutes > 0 {
		obj["limit_window_minutes"] = u.WindowMinutes
	}
	return obj
}

// HTTPBody 是 HTTP 429 的响应体。
func (u KongUsageLimit) HTTPBody(now time.Time) []byte {
	body, _ := json.Marshal(map[string]any{"error": u.errorObject(now)})
	return body
}

// WSEvent 是长连接里的错误事件：带 status 429，Codex 按 HTTP 429 的同一套规则认。
func (u KongUsageLimit) WSEvent(now time.Time) []byte {
	event, _ := json.Marshal(map[string]any{
		"type":   "error",
		"status": http.StatusTooManyRequests,
		"error":  u.errorObject(now),
	})
	return event
}
