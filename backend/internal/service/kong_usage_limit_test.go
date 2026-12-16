//go:build unit

package service

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestKongUsageLimitFromErrorClassifiesQuotaErrors(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	reset := now.Add(36 * time.Hour)

	cases := []struct {
		name    string
		err     error
		minutes int
		resets  time.Time
	}{
		{"key total quota", ErrAPIKeyQuotaExhausted, 0, time.Time{}},
		{"key 5h", ErrAPIKeyRateLimit5hExceeded, 300, time.Time{}},
		{"key 1d", ErrAPIKeyRateLimit1dExceeded, 1440, time.Time{}},
		{"key 7d", ErrAPIKeyRateLimit7dExceeded, 10080, time.Time{}},
		{"user platform daily", withWindowResetsMetadata(ErrUserPlatformDailyQuotaExhausted, reset), 1440, reset},
		{"user platform weekly", withWindowResetsMetadata(ErrUserPlatformWeeklyQuotaExhausted, reset), 10080, reset},
		{"user platform monthly", withWindowResetsMetadata(ErrUserPlatformMonthlyQuotaExhausted, reset), 43200, reset},
		{"subscription daily", ErrDailyLimitExceeded, 1440, time.Time{}},
		{"subscription weekly", ErrWeeklyLimitExceeded, 10080, time.Time{}},
		{"subscription monthly", ErrMonthlyLimitExceeded, 43200, time.Time{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ul, ok := KongUsageLimitFromError(tc.err, now)
			require.True(t, ok)
			require.Equal(t, tc.minutes, ul.WindowMinutes)
			require.True(t, tc.resets.Equal(ul.ResetsAt), "resets_at %v, want %v", ul.ResetsAt, tc.resets)
			require.NotEmpty(t, ul.Message)
		})
	}
}

func TestKongUsageLimitFromErrorLeavesOtherErrors(t *testing.T) {
	now := time.Now()
	for _, err := range []error{nil, ErrInsufficientBalance, ErrBillingServiceUnavailable, ErrSubscriptionExpired, errors.New("x")} {
		_, ok := KongUsageLimitFromError(err, now)
		require.False(t, ok, "%v", err)
	}
}

// 窗口刚过、计数还没跟上时，错误里的恢复时刻已经过去：不给。
func TestKongUsageLimitOmitsPastReset(t *testing.T) {
	now := time.Now()
	ul, ok := KongUsageLimitFromError(withWindowResetsMetadata(ErrUserPlatformDailyQuotaExhausted, now.Add(-time.Minute)), now)
	require.True(t, ok)
	require.True(t, ul.ResetsAt.IsZero())

	var body struct {
		Error map[string]any `json:"error"`
	}
	require.NoError(t, json.Unmarshal(ul.HTTPBody(now), &body))
	require.NotContains(t, body.Error, "resets_at")
	require.NotContains(t, body.Error, "resets_in_seconds")
	require.EqualValues(t, 1440, body.Error["limit_window_minutes"])
	require.Zero(t, ul.RetryAfterSeconds(now))
}

func TestKongUsageLimitBodies(t *testing.T) {
	now := time.Unix(1797300000, 0)
	ul := KongUsageLimit{Message: "Weekly usage quota exhausted for this platform.",
		ResetsAt: now.Add(90*time.Minute + 500*time.Millisecond), WindowMinutes: 10080}

	var body struct {
		Error struct {
			Type               string `json:"type"`
			Code               string `json:"code"`
			Message            string `json:"message"`
			ResetsAt           int64  `json:"resets_at"`
			ResetsInSeconds    int    `json:"resets_in_seconds"`
			LimitWindowMinutes int    `json:"limit_window_minutes"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(ul.HTTPBody(now), &body))
	require.Equal(t, "usage_limit_reached", body.Error.Type)
	require.Equal(t, "USAGE_LIMIT_EXCEEDED", body.Error.Code)
	require.Equal(t, ul.Message, body.Error.Message)
	require.Equal(t, ul.ResetsAt.Unix(), body.Error.ResetsAt)
	require.Equal(t, 5401, body.Error.ResetsInSeconds)
	require.Equal(t, 10080, body.Error.LimitWindowMinutes)
	require.Equal(t, 5401, ul.RetryAfterSeconds(now))

	var event struct {
		Type   string          `json:"type"`
		Status int             `json:"status"`
		Error  json.RawMessage `json:"error"`
	}
	require.NoError(t, json.Unmarshal(ul.WSEvent(now), &event))
	require.Equal(t, "error", event.Type)
	require.Equal(t, 429, event.Status)
	var httpBody struct {
		Error json.RawMessage `json:"error"`
	}
	require.NoError(t, json.Unmarshal(ul.HTTPBody(now), &httpBody))
	require.JSONEq(t, string(httpBody.Error), string(event.Error))
}
