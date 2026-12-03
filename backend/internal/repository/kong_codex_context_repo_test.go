//go:build unit

package repository

import (
	"context"
	"database/sql"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func TestKongCodexContextRepository(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	repo := NewKongCodexContextRepository(db)
	ctx := context.Background()

	mock.ExpectQuery(`SELECT settings FROM kong_api_key_codex_context`).WithArgs(int64(13)).WillReturnError(sql.ErrNoRows)
	settings, err := repo.GetKongCodexContext(ctx, 13)
	require.NoError(t, err)
	require.Nil(t, settings, "没有行返回 nil")

	mock.ExpectQuery(`SELECT settings FROM kong_api_key_codex_context`).WithArgs(int64(16)).
		WillReturnRows(sqlmock.NewRows([]string{"settings"}).AddRow([]byte(`{"expand_context":false,"models":[{"model":"gpt-6.2-sol","compact_limit":260000}]}`)))
	settings, err = repo.GetKongCodexContext(ctx, 16)
	require.NoError(t, err)
	require.False(t, settings.ExpandContext)
	require.Equal(t, int64(260000), *settings.Models[0].CompactLimit)
	require.Nil(t, settings.Models[0].ContextWindow)

	mock.ExpectQuery(`SELECT settings FROM kong_api_key_codex_context`).WithArgs(int64(17)).
		WillReturnRows(sqlmock.NewRows([]string{"settings"}).AddRow([]byte(`[]`)))
	_, err = repo.GetKongCodexContext(ctx, 17)
	require.Error(t, err, "内容解析不了要报错，由上层沿用上一次的")

	mock.ExpectExec(`(?s)INSERT INTO kong_api_key_codex_context .*ON CONFLICT \(api_key_id\) DO UPDATE`).
		WithArgs(int64(16), []byte(`{"expand_context":false,"models":[]}`)).WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, repo.SaveKongCodexContext(ctx, 16, service.KongCodexContextSettings{Models: []service.KongCodexContextModel{}}))

	mock.ExpectExec(`DELETE FROM kong_api_key_codex_context`).WithArgs(int64(16)).WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, repo.SaveKongCodexContext(ctx, 16, service.KongDefaultCodexContextSettings()), "默认设置等于删除这一行")
	require.NoError(t, mock.ExpectationsWereMet())
}
