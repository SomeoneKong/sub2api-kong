package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// kongCodexContextRepository 是 key 的 Codex 上下文设置的数据库访问（raw SQL，不走 ent，理由同 kong_ticket_repo.go）。
// 表见 migrations/913_kong_api_key_codex_context.sql。
type kongCodexContextRepository struct {
	db *sql.DB
}

// NewKongCodexContextRepository 创建 Codex 上下文设置的数据库仓储。
func NewKongCodexContextRepository(db *sql.DB) service.KongCodexContextRepository {
	return &kongCodexContextRepository{db: db}
}

func (r *kongCodexContextRepository) GetKongCodexContext(ctx context.Context, apiKeyID int64) (*service.KongCodexContextSettings, error) {
	var raw []byte
	err := r.db.QueryRowContext(ctx, `SELECT settings FROM kong_api_key_codex_context WHERE api_key_id = $1`, apiKeyID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var settings service.KongCodexContextSettings
	if err := json.Unmarshal(raw, &settings); err != nil {
		return nil, fmt.Errorf("decode codex context settings: %w", err)
	}
	return &settings, nil
}

func (r *kongCodexContextRepository) SaveKongCodexContext(ctx context.Context, apiKeyID int64, settings service.KongCodexContextSettings) error {
	if settings.IsDefault() {
		_, err := r.db.ExecContext(ctx, `DELETE FROM kong_api_key_codex_context WHERE api_key_id = $1`, apiKeyID)
		return err
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	_, err = r.db.ExecContext(ctx, `
		INSERT INTO kong_api_key_codex_context (api_key_id, settings, updated_at)
		VALUES ($1, $2, now())
		ON CONFLICT (api_key_id) DO UPDATE SET settings = EXCLUDED.settings, updated_at = now()`,
		apiKeyID, raw)
	return err
}
