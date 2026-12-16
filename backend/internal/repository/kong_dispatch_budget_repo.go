package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

// kongDispatchBudgetRepository 是放行额度的数据库访问（raw SQL，不走 ent，理由同 kong_ticket_repo.go）。
// 表见 migrations/914_kong_dispatch_budget.sql。
type kongDispatchBudgetRepository struct {
	db *sql.DB
}

// NewKongDispatchBudgetRepository 创建放行额度的数据库仓储。
func NewKongDispatchBudgetRepository(db *sql.DB) service.KongDispatchBudgetRepository {
	return &kongDispatchBudgetRepository{db: db}
}

const kongDispatchBudgetColumns = `state, budget_usd, start_at, next_eval_at, evaluated_at, exempt_key_ids, updated_at`

func scanKongDispatchBudget(row interface{ Scan(...any) error }) (*service.KongDispatchBudgetSetting, error) {
	var (
		s      service.KongDispatchBudgetSetting
		exempt pq.Int64Array
	)
	if err := row.Scan(&s.State, &s.BudgetUSD, &s.StartAt, &s.NextEvalAt, &s.EvaluatedAt, &exempt, &s.UpdatedAt); err != nil {
		return nil, err
	}
	s.ExemptKeyIDs = []int64(exempt)
	if s.ExemptKeyIDs == nil {
		s.ExemptKeyIDs = []int64{}
	}
	s.StartAt, s.NextEvalAt, s.EvaluatedAt, s.UpdatedAt = s.StartAt.UTC(), s.NextEvalAt.UTC(), s.EvaluatedAt.UTC(), s.UpdatedAt.UTC()
	return &s, nil
}

func (r *kongDispatchBudgetRepository) GetKongDispatchBudget(ctx context.Context) (*service.KongDispatchBudgetSetting, error) {
	s, err := scanKongDispatchBudget(r.db.QueryRowContext(ctx, `SELECT `+kongDispatchBudgetColumns+` FROM kong_dispatch_budget WHERE id = 1`))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return s, err
}

// PutKongDispatchBudget 只在评估时刻更新、或同一评估时刻从放行改成暂停时写入（同一轮评估里改设暂停可以盖过放行，规则同
// service.kongDispatchSupersedes）。
func (r *kongDispatchBudgetRepository) PutKongDispatchBudget(ctx context.Context, s service.KongDispatchBudgetSetting) (bool, *service.KongDispatchBudgetSetting, error) {
	row := r.db.QueryRowContext(ctx, `
		INSERT INTO kong_dispatch_budget (id, state, budget_usd, start_at, next_eval_at, evaluated_at, exempt_key_ids, updated_at)
		VALUES (1, $1, $2, $3, $4, $5, $6, now())
		ON CONFLICT (id) DO UPDATE SET state = EXCLUDED.state, budget_usd = EXCLUDED.budget_usd, start_at = EXCLUDED.start_at,
			next_eval_at = EXCLUDED.next_eval_at, evaluated_at = EXCLUDED.evaluated_at, exempt_key_ids = EXCLUDED.exempt_key_ids,
			updated_at = now()
		WHERE kong_dispatch_budget.evaluated_at < EXCLUDED.evaluated_at
		   OR (kong_dispatch_budget.evaluated_at = EXCLUDED.evaluated_at AND kong_dispatch_budget.state = 'allow' AND EXCLUDED.state = 'pause')
		RETURNING `+kongDispatchBudgetColumns,
		s.State, s.BudgetUSD, s.StartAt, s.NextEvalAt, s.EvaluatedAt, pq.Array(s.ExemptKeyIDs))
	written, err := scanKongDispatchBudget(row)
	if err == nil {
		return true, written, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, nil, err
	}
	current, err := r.GetKongDispatchBudget(ctx)
	return false, current, err
}

func (r *kongDispatchBudgetRepository) SumKongDispatchSpend(ctx context.Context, start time.Time, exempt []int64, afterID int64) (float64, int64, error) {
	var (
		usd   float64
		maxID int64
	)
	err := r.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(total_cost), 0)::float8, GREATEST(COALESCE(MAX(id), 0), $3)
		FROM usage_logs
		WHERE created_at >= $1 AND id > $3 AND NOT (api_key_id = ANY($2))`,
		start, pq.Array(exempt), afterID).Scan(&usd, &maxID)
	return usd, maxID, err
}
