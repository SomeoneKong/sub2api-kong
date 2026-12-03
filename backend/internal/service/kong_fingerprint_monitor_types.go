package service

import (
	"context"
	"encoding/json"
	"time"
)

// 指纹巡测落库的状态与对外视图（设计见 DESIGN-openai-fingerprint-monitor.md §3.3、§4、§5）。

// KongFPMPair 是一个（账号, 模型）的巡测状态，整行按最新状态覆盖（kong_fingerprint_monitor_pairs.state）。
type KongFPMPair struct {
	AccountID  int64      `json:"account_id"`
	Model      string     `json:"model"`
	IncludedAt time.Time  `json:"included_at"`
	RemovedAt  *time.Time `json:"removed_at,omitempty"`
	// SlotID 是当前平时时隙。
	SlotID string `json:"slot_id,omitempty"`
	// TrackDue 是追踪的下一次到期时刻；Tracking（观察期）或 FanoutPending（待扩散检查）时才有意义。
	TrackDue      *time.Time `json:"track_due,omitempty"`
	Tracking      bool       `json:"tracking,omitempty"`
	FanoutPending bool       `json:"fanout_pending,omitempty"`
	FanoutSince   *time.Time `json:"fanout_since,omitempty"`
	// FanoutOpenedAt 是这一对触发扩散检查的时刻，同一模型 6 小时内只开一次。
	FanoutOpenedAt *time.Time `json:"fanout_opened_at,omitempty"`
	NormalStreak   int        `json:"normal_streak,omitempty"`
	EpisodeID      string     `json:"episode_id,omitempty"`
	// LastAttemptAt 是最近一次尝试（开测或被跳过）的时刻。
	LastAttemptAt *time.Time `json:"last_attempt_at,omitempty"`
	LastValidAt   *time.Time `json:"last_valid_at,omitempty"`
	LastCategory  string     `json:"last_category,omitempty"`
	// LastTestID 是最近一次已提交归类的测试。
	LastTestID string `json:"last_test_id,omitempty"`
}

// KongFPMSlot 是一个平时时隙（kong_fingerprint_monitor_slots）。
type KongFPMSlot struct {
	ID        string    `json:"id"`
	AccountID int64     `json:"account_id"`
	Model     string    `json:"model"`
	CreatedAt time.Time `json:"created_at"`
	PlannedAt time.Time `json:"planned_at"`
	// DueAt 是下一次尝试的时刻：原定时刻，或被跳过、取不到执行权之后推后的时刻。
	DueAt          time.Time `json:"due_at"`
	VerificationID string    `json:"verification_id,omitempty"`
	// StartedAt 是绑定的测试开测的时刻。
	StartedAt *time.Time `json:"started_at,omitempty"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
	// Outcome 是 tested / interrupted / skipped / removed，未结束时为空。
	Outcome  string `json:"outcome,omitempty"`
	Attempts int    `json:"attempts,omitempty"`
	// LastSkip 是最近一次被跳过的原因；以"跳过"结束时就是结果的原因。
	LastSkip string `json:"last_skip,omitempty"`
	// Category 是测成时这次测试的归类。
	Category string `json:"category,omitempty"`
}

// KongFPMShown 是一段异常显示中的结论。Until 不为空表示已被后来的结论换下。
type KongFPMShown struct {
	Category   string          `json:"category"`
	SwitchedTo string          `json:"switched_to,omitempty"`
	Since      time.Time       `json:"since"`
	Until      *time.Time      `json:"until,omitempty"`
	Evidence   KongFPMEvidence `json:"evidence"`
}

// KongFPMEpisode 是一段异常（kong_fingerprint_monitor_episodes）。
type KongFPMEpisode struct {
	ID        string     `json:"id"`
	AccountID int64      `json:"account_id"`
	Model     string     `json:"model"`
	StartedAt time.Time  `json:"started_at"`
	ShownAt   *time.Time `json:"shown_at,omitempty"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
	// EndReason 是 recovered（连续两次正常）/ stopped（不再巡测）/ unverified（从没显示过、24 小时取不到有效结果）。
	EndReason   string           `json:"end_reason,omitempty"`
	Tests       int              `json:"tests"`
	Anomalies   int              `json:"anomalies"`
	LastValidAt time.Time        `json:"last_valid_at"`
	LastAnomaly *KongFPMEvidence `json:"last_anomaly,omitempty"`
	Shown       *KongFPMShown    `json:"shown,omitempty"`
	// History 是这一段里被换下的结论，按换下的先后。
	History []KongFPMShown `json:"history,omitempty"`
}

// KongFPMRead 是一个账号最近一次巡测额度读取（kong_fingerprint_monitor_reads）。
type KongFPMRead struct {
	AccountID int64            `json:"account_id"`
	ReadAt    time.Time        `json:"read_at"`
	OK        bool             `json:"ok"`
	Error     string           `json:"error,omitempty"`
	Snapshot  *KongFPMSnapshot `json:"snapshot,omitempty"`
}

// KongFPMLoaded 是启动时读回的巡测状态。
type KongFPMLoaded struct {
	Pairs []KongFPMPair
	// Slots 只含未结束的时隙。
	Slots []KongFPMSlot
	// Episodes 含进行中的与最近 3 天结束的段。
	Episodes []KongFPMEpisode
	Reads    []KongFPMRead
}

// KongFPMStoredTest 是一次已收尾、还没有归类的巡测测试（重启补归类用）。
type KongFPMStoredTest struct {
	AccountID  int64
	Facts      KongFPMTestFacts
	FinishedAt time.Time
	// Kinds 是开测时这一次满足的时隙（base / observe / fanout），取自测试行的 context。
	Kinds []string
}

// KongFPMBatch 是一组要在同一个事务里写的状态。
type KongFPMBatch struct {
	Pairs           []KongFPMPair
	Slots           []KongFPMSlot
	Episodes        []KongFPMEpisode
	Reads           []KongFPMRead
	Classifications map[string]KongFPMEvidence
}

// KongFPMStore 是巡测状态的持久化面（repository/kong_fingerprint_monitor_repo.go）。
type KongFPMStore interface {
	LoadMonitorState(ctx context.Context) (*KongFPMLoaded, error)
	UnclassifiedMonitorTests(ctx context.Context) ([]KongFPMStoredTest, error)
	SaveMonitorBatch(ctx context.Context, b *KongFPMBatch) error
}

// KongFPMStatus 是 GET /api/v1/admin/kong/fingerprint/monitor 的内容。
type KongFPMStatus struct {
	Enabled          bool                   `json:"enabled"`
	Ready            bool                   `json:"ready"`
	Models           []string               `json:"models,omitempty"`
	IntervalHours    float64                `json:"interval_hours,omitempty"`
	NoveltyThreshold float64                `json:"novelty_threshold,omitempty"`
	GeneratedAt      time.Time              `json:"generated_at"`
	Coverage         KongFPMCoverage        `json:"coverage"`
	Accounts         []KongFPMAccountStatus `json:"accounts"`
	Recent           []KongFPMEvent         `json:"recent"`
	// Library 是指纹库：现行库与来源、目录里的候选与上一版、最近一次换库、启动时被拒的错误、巡测与哨兵各自的状态。
	// 巡测本身没运行时照样返回（指纹测试不可用时为空）。
	Library *KongFPBankStatus `json:"library,omitempty"`
}

// KongFPMCoverage 是覆盖情况。
type KongFPMCoverage struct {
	Pairs int `json:"pairs"`
	// CheckedRecently 是最近 T + 1 小时内有有效测试的对数。
	CheckedRecently int            `json:"checked_recently"`
	RecentHours     float64        `json:"recent_hours"`
	Skipping        map[string]int `json:"skipping"`
	Watching        int            `json:"watching"`
	WatchingStale   int            `json:"watching_stale"`
	Shown           int            `json:"shown"`
}

// KongFPMAccountStatus 是一个账号的各目标模型。
type KongFPMAccountStatus struct {
	AccountID int64               `json:"account_id"`
	Models    []KongFPMPairStatus `json:"models"`
}

// KongFPMPairStatus 是一个（账号, 模型）的状态。
type KongFPMPairStatus struct {
	Model string `json:"model"`
	// State 是 normal / watching / shown。
	State         string          `json:"state"`
	Shown         *KongFPMShown   `json:"shown,omitempty"`
	ShownAt       *time.Time      `json:"shown_at,omitempty"`
	Episode       *KongFPMEpisode `json:"episode,omitempty"`
	Stale         bool            `json:"stale,omitempty"`
	LastAttemptAt *time.Time      `json:"last_attempt_at,omitempty"`
	LastValidAt   *time.Time      `json:"last_valid_at,omitempty"`
	LastCategory  string          `json:"last_category,omitempty"`
	NextBaseAt    *time.Time      `json:"next_base_at,omitempty"`
	NextTrackAt   *time.Time      `json:"next_track_at,omitempty"`
	SkipReason    string          `json:"skip_reason,omitempty"`
}

// KongFPMEvent 是最近 3 天显示过的段的一件事：开始显示（shown）、换了结论（changed）、结束（ended）。
type KongFPMEvent struct {
	Kind      string        `json:"kind"`
	At        time.Time     `json:"at"`
	AccountID int64         `json:"account_id"`
	Model     string        `json:"model"`
	EpisodeID string        `json:"episode_id"`
	StartedAt time.Time     `json:"started_at"`
	Shown     *KongFPMShown `json:"shown,omitempty"`
	Previous  *KongFPMShown `json:"previous,omitempty"`
	EndReason string        `json:"end_reason,omitempty"`
	Tests     int           `json:"tests"`
	Anomalies int           `json:"anomalies"`
}

// KongFPRecordFilter 是导出测试记录的条件（GET /api/v1/admin/kong/fingerprint/records）。
type KongFPRecordFilter struct {
	Origin    string
	AccountID int64
	Model     string
	// AfterStarted、AfterID 是上一页最后一项的排序键；都为零值时从头取。
	AfterStarted time.Time
	AfterID      string
	// Limit 是这一页的测试数，调用方按 KongFPRecordsDefaultLimit、KongFPRecordsMaxLimit 定好。
	Limit int
}

// KongFPRecord 是一次测试连同它的全部份。
type KongFPRecord struct {
	VerificationID string             `json:"verification_id"`
	AccountID      int64              `json:"account_id"`
	TargetModel    string             `json:"target_model"`
	ProxyID        *int64             `json:"proxy_id,omitempty"`
	StartedAt      time.Time          `json:"started_at"`
	FinishedAt     *time.Time         `json:"finished_at,omitempty"`
	Execution      string             `json:"execution,omitempty"`
	EndReason      string             `json:"end_reason,omitempty"`
	Verdict        string             `json:"verdict,omitempty"`
	RuleVersion    string             `json:"rule_version"`
	Origin         string             `json:"origin,omitempty"`
	Decided        string             `json:"decided,omitempty"`
	Context        json.RawMessage    `json:"context,omitempty"`
	Parts          []KongFPRecordPart `json:"parts"`
}

// KongFPRecordPart 是一份挑战的记录。
type KongFPRecordPart struct {
	PartIndex        int             `json:"part_index"`
	CreatedAt        time.Time       `json:"created_at"`
	ChallengeID      string          `json:"challenge_id"`
	AnswerText       string          `json:"answer_text,omitempty"`
	SectionCount     int             `json:"section_count"`
	Scores           json.RawMessage `json:"scores,omitempty"`
	SectionScores    json.RawMessage `json:"section_scores,omitempty"`
	PartAttribution  string          `json:"part_attribution,omitempty"`
	CumProbability   *float64        `json:"cum_probability,omitempty"`
	LibraryVersion   json.RawMessage `json:"library_version,omitempty"`
	ParseValid       bool            `json:"parse_valid"`
	CountedInAverage bool            `json:"counted_in_average"`
	InvalidReason    string          `json:"invalid_reason,omitempty"`
	LatencyMs        *int            `json:"latency_ms,omitempty"`
	OutputTokens     *int            `json:"output_tokens,omitempty"`
	ReportedModel    string          `json:"reported_model,omitempty"`
	Novelty          *float64        `json:"novelty,omitempty"`
}

// KongFPRecordsReader 是导出接口读库的面。
type KongFPRecordsReader interface {
	// ListFingerprintRecords 只返回开始已超过 1 小时的测试，按 (started_at, verification_id) 排序。
	ListFingerprintRecords(ctx context.Context, f KongFPRecordFilter) ([]KongFPRecord, error)
	// ListMonitorSlots 返回原定时刻落在 [since, until) 里、或存在期间（建立到结束）与它相交的平时时隙。
	ListMonitorSlots(ctx context.Context, since, until time.Time) ([]KongFPMSlot, error)
}

// 导出接口每页的测试数。
const (
	KongFPRecordsDefaultLimit = 200
	KongFPRecordsMaxLimit     = 1000
)
