package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

// 指纹巡测的持久化（迁移 912）：巡测状态、异常段、平时时隙、额度读取，以及测试记录与时隙的导出。设计见
// DESIGN-openai-fingerprint-monitor.md §4、§5。纯 SQL，不走 ent。

// KongFingerprintMonitorRepository 实现 service.KongFPMStore 与 service.KongFPRecordsReader。
type KongFingerprintMonitorRepository struct {
	db *sql.DB
}

// NewKongFingerprintMonitorRepository 创建仓储。
func NewKongFingerprintMonitorRepository(db *sql.DB) *KongFingerprintMonitorRepository {
	return &KongFingerprintMonitorRepository{db: db}
}

var (
	_ service.KongFPMStore        = (*KongFingerprintMonitorRepository)(nil)
	_ service.KongFPRecordsReader = (*KongFingerprintMonitorRepository)(nil)
)

const (
	// kongFPRecordsSettle：开始超过这么久的测试一定已经结束或已中断，不会再变（一次测试最多 4 份、每份 180 秒）。
	kongFPRecordsSettle = time.Hour
	kongFPMRecentEnded  = 72 * time.Hour
)

// LoadMonitorState 读回各对的状态、未结束的时隙、进行中与最近 3 天结束的段、各账号最近一次额度读取。
func (r *KongFingerprintMonitorRepository) LoadMonitorState(ctx context.Context) (*service.KongFPMLoaded, error) {
	out := &service.KongFPMLoaded{}
	if err := r.loadJSONRows(ctx, `SELECT state FROM kong_fingerprint_monitor_pairs`, nil, func(raw []byte) error {
		var p service.KongFPMPair
		if err := json.Unmarshal(raw, &p); err != nil {
			return err
		}
		out.Pairs = append(out.Pairs, p)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("load monitor pairs: %w", err)
	}
	if err := r.loadJSONRows(ctx, `SELECT detail FROM kong_fingerprint_monitor_slots WHERE ended_at IS NULL`, nil, func(raw []byte) error {
		var s service.KongFPMSlot
		if err := json.Unmarshal(raw, &s); err != nil {
			return err
		}
		out.Slots = append(out.Slots, s)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("load monitor slots: %w", err)
	}
	if err := r.loadJSONRows(ctx,
		`SELECT detail FROM kong_fingerprint_monitor_episodes WHERE ended_at IS NULL OR ended_at > $1`,
		[]any{time.Now().Add(-kongFPMRecentEnded).UTC()}, func(raw []byte) error {
			var e service.KongFPMEpisode
			if err := json.Unmarshal(raw, &e); err != nil {
				return err
			}
			out.Episodes = append(out.Episodes, e)
			return nil
		}); err != nil {
		return nil, fmt.Errorf("load monitor episodes: %w", err)
	}
	rows, err := r.db.QueryContext(ctx, `SELECT account_id, read_at, ok, error, snapshot FROM kong_fingerprint_monitor_reads`)
	if err != nil {
		return nil, fmt.Errorf("load monitor reads: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rd service.KongFPMRead
		var errText sql.NullString
		var snap []byte
		if err := rows.Scan(&rd.AccountID, &rd.ReadAt, &rd.OK, &errText, &snap); err != nil {
			return nil, fmt.Errorf("scan monitor read: %w", err)
		}
		rd.Error = errText.String
		if len(snap) > 0 {
			var s service.KongFPMSnapshot
			if err := json.Unmarshal(snap, &s); err != nil {
				return nil, fmt.Errorf("decode monitor read snapshot (account %d): %w", rd.AccountID, err)
			}
			rd.Snapshot = &s
		}
		out.Reads = append(out.Reads, rd)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load monitor reads: %w", err)
	}
	var metaRaw []byte
	err = r.db.QueryRowContext(ctx, `SELECT value FROM kong_fingerprint_monitor_meta WHERE key = 'baseline'`).Scan(&metaRaw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("load monitor meta: %w", err)
	}
	if len(metaRaw) > 0 {
		var meta service.KongFPMMeta
		if err := json.Unmarshal(metaRaw, &meta); err != nil {
			return nil, fmt.Errorf("decode monitor meta: %w", err)
		}
		out.Meta = &meta
	}
	idRows, err := r.db.QueryContext(ctx, `SELECT account_id, identity FROM kong_fingerprint_monitor_identities`)
	if err != nil {
		return nil, fmt.Errorf("load monitor identities: %w", err)
	}
	defer func() { _ = idRows.Close() }()
	out.Identities = make(map[int64]string)
	for idRows.Next() {
		var accID int64
		var ident string
		if err := idRows.Scan(&accID, &ident); err != nil {
			return nil, fmt.Errorf("scan monitor identity: %w", err)
		}
		out.Identities[accID] = ident
	}
	if err := idRows.Err(); err != nil {
		return nil, fmt.Errorf("load monitor identities: %w", err)
	}
	return out, nil
}

func (r *KongFingerprintMonitorRepository) loadJSONRows(ctx context.Context, query string, args []any, each func([]byte) error) error {
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		if err := each(raw); err != nil {
			return err
		}
	}
	return rows.Err()
}

// UnclassifiedMonitorTests 找出全部已收尾、还没有归类的巡测测试，连同各份的回报名、有效性与 novelty，以及开测时库版本里的
// 摘要与未发布类名单。
func (r *KongFingerprintMonitorRepository) UnclassifiedMonitorTests(ctx context.Context) ([]service.KongFPMStoredTest, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT verification_id, account_id, target_model, started_at, finished_at, execution, verdict, end_reason, decided, rule_version, context
		   FROM kong_fingerprint_tests
		  WHERE origin = $1 AND finished_at IS NOT NULL AND (context -> 'classification') IS NULL
		  ORDER BY finished_at, started_at, verification_id`, service.KongFingerprintOriginMonitor)
	if err != nil {
		return nil, fmt.Errorf("query unclassified monitor tests: %w", err)
	}
	var out []service.KongFPMStoredTest
	index := map[string]int{}
	for rows.Next() {
		var t service.KongFPMStoredTest
		var execution, verdict, endReason, decided, ruleVersion sql.NullString
		var rawContext []byte
		if err := rows.Scan(&t.Facts.TestID, &t.AccountID, &t.Facts.Target, &t.Facts.StartedAt, &t.FinishedAt, &execution, &verdict,
			&endReason, &decided, &ruleVersion, &rawContext); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan unclassified monitor test: %w", err)
		}
		t.Facts.Execution, t.Facts.Verdict, t.Facts.EndReason, t.Facts.FingerprintDecided, t.Facts.RuleVersion =
			execution.String, verdict.String, endReason.String, decided.String, ruleVersion.String
		var c struct {
			Slots             []string                         `json:"slots"`
			Threshold         *float64                         `json:"novelty_threshold"`
			CompletionSummary *service.KongFPCompletionSummary `json:"completion_summary"`
			// Library 是开测时的库版本；升级前的旧记录没有未发布类名单与第一层参数，按零值。
			Library struct {
				Digest             string              `json:"digest"`
				Unreleased         []string            `json:"unreleased"`
				UnreleasedFamilies map[string][]string `json:"unreleased_families"`
				Beta1              float64             `json:"beta1"`
				Tau                float64             `json:"tau"`
			} `json:"library"`
		}
		if len(rawContext) > 0 {
			_ = json.Unmarshal(rawContext, &c)
		}
		t.Kinds = c.Slots
		if c.Threshold != nil {
			t.Facts.Threshold = *c.Threshold
		}
		t.Facts.LibraryDigest, t.Facts.Unreleased = c.Library.Digest, c.Library.Unreleased
		t.Facts.UnreleasedFamilies = c.Library.UnreleasedFamilies
		t.Facts.CompletionSummary = c.CompletionSummary
		t.Facts.Beta1, t.Facts.Tau = c.Library.Beta1, c.Library.Tau
		index[t.Facts.TestID] = len(out)
		out = append(out, t)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("query unclassified monitor tests: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(out))
	for _, t := range out {
		ids = append(ids, t.Facts.TestID)
	}
	parts, err := r.db.QueryContext(ctx,
		`SELECT verification_id, part_index, created_at, answer_text, reported_model, counted_in_average, novelty, part_attribution, scores
		   FROM kong_fingerprint_probes
		  WHERE verification_id = ANY($1::uuid[])
		  ORDER BY verification_id, part_index`, pq.Array(ids))
	if err != nil {
		return nil, fmt.Errorf("query unclassified monitor parts: %w", err)
	}
	defer func() { _ = parts.Close() }()
	for parts.Next() {
		var id string
		var answer, reported, attribution sql.NullString
		var p service.KongFingerprintRunPart
		var novelty sql.NullFloat64
		var rawScores []byte
		if err := parts.Scan(&id, &p.PartIndex, &p.CreatedAt, &answer, &reported, &p.Valid, &novelty, &attribution, &rawScores); err != nil {
			return nil, fmt.Errorf("scan unclassified monitor part: %w", err)
		}
		p.AnswerText = answer.String
		p.ReportedModel = reported.String
		p.Attribution = attribution.String
		p.Persisted = true
		if novelty.Valid {
			v := novelty.Float64
			p.Novelty = &v
		}
		if p.Valid && len(rawScores) > 0 {
			var rawMap map[string]*float64
			if err := json.Unmarshal(rawScores, &rawMap); err == nil && len(rawMap) > 0 {
				scores := make(map[string]float64, len(rawMap))
				ok := true
				for k, v := range rawMap {
					if v == nil {
						ok = false
						break
					}
					scores[k] = *v
				}
				if ok {
					p.Scores = scores
				}
			}
		}
		if i, ok := index[id]; ok {
			out[i].Facts.Parts = append(out[i].Facts.Parts, p)
		}
	}
	return out, parts.Err()
}

// SaveMonitorBatch 在一个事务里写一组状态：各行按传入的最新状态覆盖，归类补进测试行的 context。
func (r *KongFingerprintMonitorRepository) SaveMonitorBatch(ctx context.Context, b *service.KongFPMBatch) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, p := range b.Pairs {
		raw, err := json.Marshal(p)
		if err != nil {
			return fmt.Errorf("marshal monitor pair: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO kong_fingerprint_monitor_pairs (account_id, target_model, state, updated_at)
			 VALUES ($1, $2, $3, now())
			 ON CONFLICT (account_id, target_model) DO UPDATE SET state = EXCLUDED.state, updated_at = now()`,
			p.AccountID, p.Model, string(raw)); err != nil {
			return fmt.Errorf("save monitor pair: %w", err)
		}
	}
	for _, s := range b.Slots {
		raw, err := json.Marshal(s)
		if err != nil {
			return fmt.Errorf("marshal monitor slot: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO kong_fingerprint_monitor_slots
				(id, account_id, target_model, created_at, planned_at, verification_id, ended_at, outcome, detail)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			 ON CONFLICT (id) DO UPDATE SET verification_id = EXCLUDED.verification_id, ended_at = EXCLUDED.ended_at,
				outcome = EXCLUDED.outcome, detail = EXCLUDED.detail`,
			s.ID, s.AccountID, s.Model, s.CreatedAt.UTC(), s.PlannedAt.UTC(), kongNullString(s.VerificationID),
			kongNullTime(s.EndedAt), kongNullString(s.Outcome), string(raw)); err != nil {
			return fmt.Errorf("save monitor slot: %w", err)
		}
	}
	for _, e := range b.Episodes {
		raw, err := json.Marshal(e)
		if err != nil {
			return fmt.Errorf("marshal monitor episode: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO kong_fingerprint_monitor_episodes
				(id, account_id, target_model, started_at, shown_at, ended_at, end_reason, detail, updated_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now())
			 ON CONFLICT (id) DO UPDATE SET shown_at = EXCLUDED.shown_at, ended_at = EXCLUDED.ended_at,
				end_reason = EXCLUDED.end_reason, detail = EXCLUDED.detail, updated_at = now()`,
			e.ID, e.AccountID, e.Model, e.StartedAt.UTC(), kongNullTime(e.ShownAt), kongNullTime(e.EndedAt),
			kongNullString(e.EndReason), string(raw)); err != nil {
			return fmt.Errorf("save monitor episode: %w", err)
		}
	}
	for _, rd := range b.Reads {
		var snap any
		if rd.Snapshot != nil {
			raw, err := json.Marshal(rd.Snapshot)
			if err != nil {
				return fmt.Errorf("marshal monitor read snapshot: %w", err)
			}
			snap = string(raw)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO kong_fingerprint_monitor_reads (account_id, read_at, ok, error, snapshot)
			 VALUES ($1, $2, $3, $4, $5)
			 ON CONFLICT (account_id) DO UPDATE SET read_at = EXCLUDED.read_at, ok = EXCLUDED.ok,
				error = EXCLUDED.error, snapshot = EXCLUDED.snapshot`,
			rd.AccountID, rd.ReadAt.UTC(), rd.OK, kongNullString(rd.Error), snap); err != nil {
			return fmt.Errorf("save monitor read: %w", err)
		}
	}
	if b.InitTest != nil {
		rec := b.InitTest
		var testContext any
		if len(rec.Context) > 0 {
			raw, err := json.Marshal(rec.Context)
			if err != nil {
				return fmt.Errorf("marshal monitor init test context: %w", err)
			}
			testContext = string(raw)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO kong_fingerprint_tests
				(verification_id, account_id, target_model, proxy_id, started_at, rule_version, origin, context)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			 ON CONFLICT (verification_id) DO NOTHING`,
			rec.VerificationID, rec.AccountID, rec.TargetModel, rec.ProxyID, rec.StartedAt.UTC(), rec.RuleVersion,
			kongNullString(rec.Origin), testContext); err != nil {
			return fmt.Errorf("insert monitor init test: %w", err)
		}
	}
	for _, rec := range b.FinishTests {
		if rec == nil {
			continue
		}
		var summary any
		if rec.CompletionSummary != nil {
			raw, err := json.Marshal(rec.CompletionSummary)
			if err != nil {
				return fmt.Errorf("marshal monitor finish summary: %w", err)
			}
			summary = string(raw)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE kong_fingerprint_tests
			    SET finished_at = $2, execution = $3, end_reason = $4, verdict = $5, decided = $6,
			        context = CASE WHEN $7::jsonb IS NULL THEN context
			                       ELSE COALESCE(context, '{}'::jsonb) || jsonb_build_object('completion_summary', $7::jsonb)
			                  END
			  WHERE verification_id = $1`,
			rec.VerificationID, rec.FinishedAt.UTC(), rec.Execution, rec.EndReason, kongNullString(rec.Verdict),
			kongNullString(rec.Decided), summary); err != nil {
			return fmt.Errorf("backfill monitor finish test: %w", err)
		}
	}
	if b.Meta != nil {
		raw, err := json.Marshal(b.Meta)
		if err != nil {
			return fmt.Errorf("marshal monitor meta: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO kong_fingerprint_monitor_meta (key, value, updated_at)
			 VALUES ('baseline', $1, now())
			 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()
			 WHERE COALESCE((kong_fingerprint_monitor_meta.value->>'baseline_seq')::bigint, 0)
			       <= COALESCE((EXCLUDED.value->>'baseline_seq')::bigint, 0)`,
			string(raw)); err != nil {
			return fmt.Errorf("save monitor meta: %w", err)
		}
	}
	for accID, ident := range b.Identities {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO kong_fingerprint_monitor_identities (account_id, identity, updated_at)
			 VALUES ($1, $2, now())
			 ON CONFLICT (account_id) DO UPDATE SET identity = EXCLUDED.identity, updated_at = now()`,
			accID, ident); err != nil {
			return fmt.Errorf("save monitor identity: %w", err)
		}
	}
	for id, ev := range b.Classifications {
		raw, err := json.Marshal(ev)
		if err != nil {
			return fmt.Errorf("marshal monitor classification: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE kong_fingerprint_tests
			    SET context = COALESCE(context, '{}'::jsonb) || jsonb_build_object('classification', $2::jsonb)
			  WHERE verification_id = $1`, id, string(raw)); err != nil {
			return fmt.Errorf("save monitor classification: %w", err)
		}
	}
	return tx.Commit()
}

// EpisodeTests 读取归属指定异常段（按 context.classification.episode_id）且 started_at >= since 的已持久化测试与全部探测原文。
func (r *KongFingerprintMonitorRepository) EpisodeTests(ctx context.Context, episodeID string, accountID int64, model string, since time.Time) ([]service.KongFPMReplayTest, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT verification_id, account_id, target_model, started_at, finished_at, rule_version, end_reason, context
		   FROM kong_fingerprint_tests
		  WHERE origin = $1
		    AND account_id = $2
		    AND target_model = $3
		    AND started_at >= $4
		    AND context -> 'classification' ->> 'episode_id' = $5
		  ORDER BY started_at, verification_id`,
		service.KongFingerprintOriginMonitor, accountID, model, since.UTC().Truncate(time.Microsecond), episodeID)
	if err != nil {
		return nil, fmt.Errorf("query episode tests: %w", err)
	}
	var out []service.KongFPMReplayTest
	index := map[string]int{}
	for rows.Next() {
		var t service.KongFPMReplayTest
		var finished sql.NullTime
		var ruleVersion, endReason sql.NullString
		var rawContext []byte
		if err := rows.Scan(&t.VerificationID, &t.AccountID, &t.TargetModel, &t.StartedAt, &finished, &ruleVersion, &endReason, &rawContext); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan episode test: %w", err)
		}
		if finished.Valid {
			t.FinishedAt = finished.Time
		}
		t.RuleVersion = ruleVersion.String
		t.EndReason = endReason.String
		var c struct {
			Threshold         *float64                         `json:"novelty_threshold"`
			CompletionSummary *service.KongFPCompletionSummary `json:"completion_summary"`
			Classification    struct {
				Category      string `json:"category"`
				ReportedModel string `json:"reported_model"`
			} `json:"classification"`
		}
		if len(rawContext) > 0 {
			_ = json.Unmarshal(rawContext, &c)
		}
		if c.Threshold != nil {
			t.Threshold = *c.Threshold
		}
		t.CompletionSummary = c.CompletionSummary
		t.Category = c.Classification.Category
		t.ReportedModel = c.Classification.ReportedModel
		index[t.VerificationID] = len(out)
		out = append(out, t)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("query episode tests: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(out))
	for _, t := range out {
		ids = append(ids, t.VerificationID)
	}
	parts, err := r.db.QueryContext(ctx,
		`SELECT verification_id, part_index, created_at, answer_text, reported_model, counted_in_average, scores, library_version
		   FROM kong_fingerprint_probes
		  WHERE verification_id = ANY($1::uuid[])
		  ORDER BY verification_id, part_index`, pq.Array(ids))
	if err != nil {
		return nil, fmt.Errorf("query episode test parts: %w", err)
	}
	defer func() { _ = parts.Close() }()
	for parts.Next() {
		var id string
		var p service.KongFPMReplayPart
		var answer, reported sql.NullString
		var rawScores, rawLib []byte
		if err := parts.Scan(&id, &p.PartIndex, &p.CreatedAt, &answer, &reported, &p.Valid, &rawScores, &rawLib); err != nil {
			return nil, fmt.Errorf("scan episode test part: %w", err)
		}
		p.VerificationID = id
		p.AnswerText = answer.String
		p.ReportedModel = reported.String
		if p.Valid && len(rawScores) > 0 {
			var rawMap map[string]*float64
			if err := json.Unmarshal(rawScores, &rawMap); err == nil && len(rawMap) > 0 {
				scores := make(map[string]float64, len(rawMap))
				ok := true
				for k, v := range rawMap {
					if v == nil {
						ok = false
						break
					}
					scores[k] = *v
				}
				if ok {
					p.Scores = scores
				}
			}
		}
		if len(rawLib) > 0 {
			var lib struct {
				Digest string `json:"digest"`
			}
			if err := json.Unmarshal(rawLib, &lib); err == nil {
				p.LibraryDigest = lib.Digest
			}
		}
		if i, ok := index[id]; ok {
			out[i].Parts = append(out[i].Parts, p)
		}
	}
	return out, parts.Err()
}

// TestExists 核查指定测试是否已落盘于 kong_fingerprint_tests。
func (r *KongFingerprintMonitorRepository) TestExists(ctx context.Context, verificationID string) (bool, error) {
	var exists bool
	if err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM kong_fingerprint_tests WHERE verification_id = $1)`, verificationID).Scan(&exists); err != nil {
		return false, fmt.Errorf("check fingerprint test exists: %w", err)
	}
	return exists, nil
}

// ListTestProbes 按 verification_id 回读数据库实际落盘的全部探测记录（含原文、份序与落库时刻）。
func (r *KongFingerprintMonitorRepository) ListTestProbes(ctx context.Context, verificationID string) ([]service.KongFPMReplayPart, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT part_index, created_at, answer_text, reported_model, counted_in_average, scores, library_version
		   FROM kong_fingerprint_probes
		  WHERE verification_id = $1
		  ORDER BY part_index`, verificationID)
	if err != nil {
		return nil, fmt.Errorf("list test probes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []service.KongFPMReplayPart
	for rows.Next() {
		var p service.KongFPMReplayPart
		var answer, reported sql.NullString
		var rawScores, rawLib []byte
		if err := rows.Scan(&p.PartIndex, &p.CreatedAt, &answer, &reported, &p.Valid, &rawScores, &rawLib); err != nil {
			return nil, fmt.Errorf("scan test probe: %w", err)
		}
		p.VerificationID = verificationID
		p.AnswerText = answer.String
		p.ReportedModel = reported.String
		if p.Valid && len(rawScores) > 0 {
			var rawMap map[string]*float64
			if err := json.Unmarshal(rawScores, &rawMap); err == nil && len(rawMap) > 0 {
				scores := make(map[string]float64, len(rawMap))
				ok := true
				for k, v := range rawMap {
					if v == nil {
						ok = false
						break
					}
					scores[k] = *v
				}
				if ok {
					p.Scores = scores
				}
			}
		}
		if len(rawLib) > 0 {
			var lib struct {
				Digest string `json:"digest"`
			}
			if err := json.Unmarshal(rawLib, &lib); err == nil {
				p.LibraryDigest = lib.Digest
			}
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// LoadEpisode 按 ID 回读数据库中最新已持久化的异常段（不存在返回 nil, nil）。
func (r *KongFingerprintMonitorRepository) LoadEpisode(ctx context.Context, episodeID string) (*service.KongFPMEpisode, error) {
	var raw []byte
	err := r.db.QueryRowContext(ctx, `SELECT detail FROM kong_fingerprint_monitor_episodes WHERE id = $1`, episodeID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load episode: %w", err)
	}
	var ep service.KongFPMEpisode
	if err := json.Unmarshal(raw, &ep); err != nil {
		return nil, fmt.Errorf("decode episode: %w", err)
	}
	return &ep, nil
}

// IsTestClassified 核查指定测试是否已在 context.classification 中落盘。
func (r *KongFingerprintMonitorRepository) IsTestClassified(ctx context.Context, verificationID string) (bool, error) {
	var ok bool
	if err := r.db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM kong_fingerprint_tests WHERE verification_id = $1 AND (context -> 'classification') IS NOT NULL)`,
		verificationID).Scan(&ok); err != nil {
		return false, fmt.Errorf("check test classified: %w", err)
	}
	return ok, nil
}

// MarkInterruptedMonitorTests 在启动恢复时为上次进程遗留的未收尾巡测测试标记明确中断终态（含纯追踪与扩散检查）。
func (r *KongFingerprintMonitorRepository) MarkInterruptedMonitorTests(ctx context.Context, before time.Time) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE kong_fingerprint_tests
		    SET execution = 'cancelled',
		        end_reason = 'interrupted',
		        context = COALESCE(context, '{}'::jsonb) || '{"interrupted":true}'::jsonb
		  WHERE origin = $1
		    AND finished_at IS NULL
		    AND started_at < $2
		    AND COALESCE(execution, '') = ''`,
		service.KongFingerprintOriginMonitor, before.UTC().Truncate(time.Microsecond))
	if err != nil {
		return fmt.Errorf("mark interrupted monitor tests: %w", err)
	}
	return nil
}

// MarkInterruptedMonitorTest 按 verification_id 标记单条未收尾巡测测试为明确中断终态。
func (r *KongFingerprintMonitorRepository) MarkInterruptedMonitorTest(ctx context.Context, verificationID string) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE kong_fingerprint_tests
		    SET execution = 'cancelled',
		        end_reason = 'interrupted',
		        context = COALESCE(context, '{}'::jsonb) || '{"interrupted":true}'::jsonb
		  WHERE verification_id = $1
		    AND finished_at IS NULL
		    AND COALESCE(execution, '') = ''`,
		verificationID)
	if err != nil {
		return fmt.Errorf("mark interrupted monitor test: %w", err)
	}
	return nil
}

func kongNullTime(t *time.Time) sql.NullTime {
	if t == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: t.UTC(), Valid: true}
}

// ListFingerprintRecords 导出开始已超过 1 小时的测试，连同全部份；当 f.IDs 非空时按 ID 精确回查。
func (r *KongFingerprintMonitorRepository) ListFingerprintRecords(ctx context.Context, f service.KongFPRecordFilter) ([]service.KongFPRecord, error) {
	limit := f.Limit
	if limit <= 0 || limit > service.KongFPRecordsMaxLimit {
		return nil, fmt.Errorf("list fingerprint records: limit %d 不在 1..%d 之间", limit, service.KongFPRecordsMaxLimit)
	}
	var args []any
	where := ""
	add := func(cond string, v any) {
		args = append(args, v)
		if where == "" {
			where = fmt.Sprintf(cond, len(args))
		} else {
			where += fmt.Sprintf(" AND "+cond, len(args))
		}
	}
	if len(f.IDs) > 0 {
		add("verification_id = ANY($%d::uuid[])", pq.Array(f.IDs))
	} else {
		add("started_at < $%d", time.Now().Add(-kongFPRecordsSettle).UTC())
	}
	if f.Origin != "" {
		add("origin = $%d", f.Origin)
	}
	if f.AccountID > 0 {
		add("account_id = $%d", f.AccountID)
	}
	if f.Model != "" {
		add("target_model = $%d", f.Model)
	}
	if !f.AfterStarted.IsZero() && len(f.IDs) == 0 {
		args = append(args, f.AfterStarted.UTC(), f.AfterID)
		where += fmt.Sprintf(" AND (started_at, verification_id::text) > ($%d, $%d)", len(args)-1, len(args))
	}
	args = append(args, limit)
	rows, err := r.db.QueryContext(ctx, fmt.Sprintf(
		`SELECT verification_id, account_id, target_model, proxy_id, started_at, finished_at, execution, end_reason,
		        verdict, rule_version, origin, decided, context
		   FROM kong_fingerprint_tests
		  WHERE %s
		  ORDER BY started_at, verification_id::text
		  LIMIT $%d`, where, len(args)), args...)
	if err != nil {
		return nil, fmt.Errorf("list fingerprint records: %w", err)
	}
	var out []service.KongFPRecord
	index := map[string]int{}
	for rows.Next() {
		var rec service.KongFPRecord
		var proxyID sql.NullInt64
		var finished sql.NullTime
		var execution, endReason, verdict, origin, decided sql.NullString
		var rawContext []byte
		if err := rows.Scan(&rec.VerificationID, &rec.AccountID, &rec.TargetModel, &proxyID, &rec.StartedAt, &finished,
			&execution, &endReason, &verdict, &rec.RuleVersion, &origin, &decided, &rawContext); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan fingerprint record: %w", err)
		}
		if proxyID.Valid {
			v := proxyID.Int64
			rec.ProxyID = &v
		}
		if finished.Valid {
			v := finished.Time
			rec.FinishedAt = &v
		}
		rec.Execution, rec.EndReason, rec.Verdict, rec.Origin, rec.Decided =
			execution.String, endReason.String, verdict.String, origin.String, decided.String
		if len(rawContext) > 0 {
			rec.Context = json.RawMessage(rawContext)
		}
		rec.Parts = []service.KongFPRecordPart{}
		index[rec.VerificationID] = len(out)
		out = append(out, rec)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list fingerprint records: %w", err)
	}
	if len(out) == 0 {
		return []service.KongFPRecord{}, nil
	}
	ids := make([]string, 0, len(out))
	for _, rec := range out {
		ids = append(ids, rec.VerificationID)
	}
	parts, err := r.db.QueryContext(ctx,
		`SELECT verification_id, part_index, created_at, challenge_id, answer_text, digit_count, scores, section_scores,
		        part_attribution, cum_probability, library_version, parse_valid, counted_in_average, invalid_reason,
		        latency_ms, output_tokens, reported_model, novelty
		   FROM kong_fingerprint_probes
		  WHERE verification_id = ANY($1::uuid[])
		  ORDER BY verification_id, part_index`, pq.Array(ids))
	if err != nil {
		return nil, fmt.Errorf("list fingerprint record parts: %w", err)
	}
	defer func() { _ = parts.Close() }()
	for parts.Next() {
		var id string
		var p service.KongFPRecordPart
		var answer, attribution, invalid, reported sql.NullString
		var scores, sections, library []byte
		var cum, novelty sql.NullFloat64
		var latency, tokens sql.NullInt64
		if err := parts.Scan(&id, &p.PartIndex, &p.CreatedAt, &p.ChallengeID, &answer, &p.SectionCount, &scores, &sections,
			&attribution, &cum, &library, &p.ParseValid, &p.CountedInAverage, &invalid, &latency, &tokens, &reported,
			&novelty); err != nil {
			return nil, fmt.Errorf("scan fingerprint record part: %w", err)
		}
		p.AnswerText, p.PartAttribution, p.InvalidReason, p.ReportedModel =
			answer.String, attribution.String, invalid.String, reported.String
		p.Scores, p.SectionScores, p.LibraryVersion = kongRawJSON(scores), kongRawJSON(sections), kongRawJSON(library)
		if cum.Valid {
			v := cum.Float64
			p.CumProbability = &v
		}
		if novelty.Valid {
			v := novelty.Float64
			p.Novelty = &v
		}
		if latency.Valid {
			v := int(latency.Int64)
			p.LatencyMs = &v
		}
		if tokens.Valid {
			v := int(tokens.Int64)
			p.OutputTokens = &v
		}
		if i, ok := index[id]; ok {
			out[i].Parts = append(out[i].Parts, p)
		}
	}
	return out, parts.Err()
}

func kongRawJSON(raw []byte) json.RawMessage {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return json.RawMessage(raw)
}

// ListMonitorSlots 返回原定时刻落在 [since, until) 里、或存在期间（建立到结束，没结束的到现在）与它相交的平时时隙。
func (r *KongFingerprintMonitorRepository) ListMonitorSlots(ctx context.Context, since, until time.Time) ([]service.KongFPMSlot, error) {
	out := []service.KongFPMSlot{}
	err := r.loadJSONRows(ctx,
		`SELECT detail FROM kong_fingerprint_monitor_slots
		  WHERE (planned_at >= $1 AND planned_at < $2)
		     OR (created_at < $2 AND (ended_at >= $1 OR ended_at IS NULL AND now() >= $1))
		  ORDER BY planned_at, id`, []any{since.UTC(), until.UTC()}, func(raw []byte) error {
			var s service.KongFPMSlot
			if err := json.Unmarshal(raw, &s); err != nil {
				return err
			}
			out = append(out, s)
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("list monitor slots: %w", err)
	}
	return out, nil
}

// ListMonitorEpisodes 返回起止区间与 [since, until) 相交的全部异常段（不限 3 天，含 hard_cuts、终态 subversion 与 subversion_history）。
func (r *KongFingerprintMonitorRepository) ListMonitorEpisodes(ctx context.Context, since, until time.Time) ([]service.KongFPMEpisode, error) {
	out := []service.KongFPMEpisode{}
	err := r.loadJSONRows(ctx,
		`SELECT detail FROM kong_fingerprint_monitor_episodes
		  WHERE started_at < $2 AND (ended_at >= $1 OR ended_at IS NULL)
		  ORDER BY started_at, id`, []any{since.UTC(), until.UTC()}, func(raw []byte) error {
			var e service.KongFPMEpisode
			if err := json.Unmarshal(raw, &e); err != nil {
				return err
			}
			out = append(out, e)
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("list monitor episodes: %w", err)
	}
	return out, nil
}
