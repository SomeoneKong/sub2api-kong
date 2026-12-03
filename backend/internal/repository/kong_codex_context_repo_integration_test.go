//go:build integration

package repository

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// key 的 Codex 上下文设置在真实库上的行为：没有行返回 nil，保存是按 key 覆盖，默认设置等于删除。用不会出现的 key ID 隔离。
func TestKongCodexContextRepositoryIntegration(t *testing.T) {
	ctx := context.Background()
	repo := NewKongCodexContextRepository(integrationDB)
	const keyID = int64(9_000_000_000_016)
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(ctx, `DELETE FROM kong_api_key_codex_context WHERE api_key_id = $1`, keyID)
	})

	settings, err := repo.GetKongCodexContext(ctx, keyID)
	require.NoError(t, err)
	require.Nil(t, settings)

	limit := int64(260000)
	first := service.KongCodexContextSettings{ExpandContext: false, Models: []service.KongCodexContextModel{{Model: "gpt-6.2-sol", CompactLimit: &limit}}}
	require.NoError(t, repo.SaveKongCodexContext(ctx, keyID, first))
	settings, err = repo.GetKongCodexContext(ctx, keyID)
	require.NoError(t, err)
	require.Equal(t, first, *settings)

	second := service.KongCodexContextSettings{ExpandContext: false, Models: []service.KongCodexContextModel{}}
	require.NoError(t, repo.SaveKongCodexContext(ctx, keyID, second))
	settings, err = repo.GetKongCodexContext(ctx, keyID)
	require.NoError(t, err)
	require.Equal(t, second, *settings)

	require.NoError(t, repo.SaveKongCodexContext(ctx, keyID, service.KongDefaultCodexContextSettings()))
	settings, err = repo.GetKongCodexContext(ctx, keyID)
	require.NoError(t, err)
	require.Nil(t, settings, "默认设置不留行")
}
