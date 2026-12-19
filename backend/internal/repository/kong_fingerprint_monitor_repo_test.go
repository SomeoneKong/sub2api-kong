//go:build unit

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// 重启补归类从测试行的原始 context 读开测时的库版本：新记录带摘要与未发布名单；升级前的旧记录有摘要、没有名单，按空名单。
func TestKongFPMUnclassifiedTestsReadLibrary(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	repo := NewKongFingerprintMonitorRepository(db)
	started := time.Date(2026, 12, 3, 1, 0, 0, 0, time.UTC)
	finished := started.Add(time.Minute)
	newContext := `{"slots":["base"],"novelty_threshold":0.1,"quota":{},` +
		`"library":{"schema":"fp-lab-text-library","digest":"digest-v6","unreleased":["sol-1201"],"beta1":1.5,"tau":0.95,"rule_version":"2"}}`
	oldContext := `{"slots":["observe"],"novelty_threshold":0.12,"library":{"digest":"digest-v5","built_at":"2026-11-18T01:31:22Z"}}`

	mock.ExpectQuery(`(?s)SELECT verification_id, account_id, target_model, started_at, finished_at, execution, verdict, end_reason, decided, context\s+FROM kong_fingerprint_tests.*WHERE origin = \$1`).
		WithArgs(service.KongFingerprintOriginMonitor).
		WillReturnRows(sqlmock.NewRows([]string{"verification_id", "account_id", "target_model", "started_at", "finished_at",
			"execution", "verdict", "end_reason", "decided", "context"}).
			AddRow("t-new", int64(7), "gpt-6.2-sol", started, finished, "completed", "mismatch", "fingerprint_confident", "sol-1201", []byte(newContext)).
			AddRow("t-old", int64(8), "gpt-6.2-sol", started, finished, "completed", "mismatch", "fingerprint_confident", "sol-1201", []byte(oldContext)))
	mock.ExpectQuery(`(?s)SELECT verification_id, reported_model, counted_in_average, novelty, part_attribution, scores\s+FROM kong_fingerprint_probes`).
		WithArgs(pq.Array([]string{"t-new", "t-old"})).
		WillReturnRows(sqlmock.NewRows([]string{"verification_id", "reported_model", "counted_in_average", "novelty", "part_attribution", "scores"}).
			AddRow("t-new", "gpt-6.2-sol", true, 0.02, "sol-1201", []byte(`{"sol-1201":-94.5,"gpt-6.2-sol":-130.0}`)).
			AddRow("t-new", "gpt-6.2-sol", true, 0.02, "sol-1201", []byte(`{"sol-1201":null,"gpt-6.2-sol":-130.0}`)).
			AddRow("t-old", nil, true, 0.03, nil, []byte(`{}`)))

	tests, err := repo.UnclassifiedMonitorTests(context.Background())
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
	require.Len(t, tests, 2)

	fresh, legacy := tests[0], tests[1]
	require.Equal(t, int64(7), fresh.AccountID)
	require.Equal(t, []string{"base"}, fresh.Kinds)
	require.Equal(t, "digest-v6", fresh.Facts.LibraryDigest)
	require.Equal(t, []string{"sol-1201"}, fresh.Facts.Unreleased)
	require.InDelta(t, 1.5, fresh.Facts.Beta1, 1e-12)
	require.InDelta(t, 0.95, fresh.Facts.Tau, 1e-12)
	require.Equal(t, 0.1, fresh.Facts.Threshold)
	require.Equal(t, "sol-1201", fresh.Facts.FingerprintDecided)
	require.Len(t, fresh.Facts.Parts, 2)
	require.Equal(t, "gpt-6.2-sol", fresh.Facts.Parts[0].ReportedModel)
	require.True(t, fresh.Facts.Parts[0].Valid)
	require.InDelta(t, 0.02, *fresh.Facts.Parts[0].Novelty, 1e-12)
	require.Equal(t, "sol-1201", fresh.Facts.Parts[0].Attribution)
	require.InDelta(t, -94.5, fresh.Facts.Parts[0].Scores["sol-1201"], 1e-12)
	require.Nil(t, fresh.Facts.Parts[1].Scores, "JSON 得分里含 null 时整份拒绝，不当成 0 分")

	require.Equal(t, []string{"observe"}, legacy.Kinds)
	require.Equal(t, "digest-v5", legacy.Facts.LibraryDigest)
	require.Empty(t, legacy.Facts.Unreleased, "升级前的记录没有名单，按空名单")
	require.Zero(t, legacy.Facts.Beta1)
	require.Zero(t, legacy.Facts.Tau)
	require.Equal(t, 0.12, legacy.Facts.Threshold)
	require.Len(t, legacy.Facts.Parts, 1)
	require.Empty(t, legacy.Facts.Parts[0].ReportedModel)
	require.Empty(t, legacy.Facts.Parts[0].Attribution)
	require.Nil(t, legacy.Facts.Parts[0].Scores)
	require.Equal(t, finished, legacy.FinishedAt)
}
