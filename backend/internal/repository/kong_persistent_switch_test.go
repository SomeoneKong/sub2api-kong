package repository

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// 候选过滤读的是调度快照的投影：开关键被裁掉，不接 persistent 的账号就会照常进候选。
func TestKongPersistentSwitchSurvivesSchedulerProjection(t *testing.T) {
	filtered := filterSchedulerExtra(map[string]any{service.KongPersistentEnabledExtraKey: false, "unrelated": 1})
	require.Equal(t, map[string]any{service.KongPersistentEnabledExtraKey: false}, filtered)
	require.False(t, (&service.Account{Extra: filtered}).KongAcceptsPersistent())
	require.False(t, isSchedulerNeutralExtraKey(service.KongPersistentEnabledExtraKey), "改开关要触发快照刷新")
}
