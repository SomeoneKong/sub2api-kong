package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

// API key 的 Codex 客户端上下文设置（设计见 DESIGN-codex-compact-limit.md）。
//
// 目录写给客户端之前按三层决定每个模型的 context_window 与 auto_compact_token_limit：
// 目录原值 → 是否扩大窗口（每把 key 一个开关，默认开）→ 按模型单独设置（可选）。

// KongCodexContextSettings 是一把 key 的设置。零值不是默认设置，默认设置用 KongDefaultCodexContextSettings。
type KongCodexContextSettings struct {
	// ExpandContext 开：窗口按网关现行规则抬到上限；关：用官方窗口。
	ExpandContext bool                    `json:"expand_context"`
	Models        []KongCodexContextModel `json:"models"`
}

// KongCodexContextModel 是某个模型的单独设置，两个数值至少填一个，空着的沿用前两层。
type KongCodexContextModel struct {
	Model         string `json:"model"`
	ContextWindow *int64 `json:"context_window,omitempty"`
	CompactLimit  *int64 `json:"compact_limit,omitempty"`
}

// UnmarshalJSON 里没写 expand_context 按默认（开）处理，免得漏写时悄悄改用官方窗口。
func (s *KongCodexContextSettings) UnmarshalJSON(raw []byte) error {
	type plain KongCodexContextSettings
	value := plain(KongDefaultCodexContextSettings())
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	*s = KongCodexContextSettings(value)
	return nil
}

// KongDefaultCodexContextSettings 是没有设置时的行为：扩大窗口，不按模型设置。
func KongDefaultCodexContextSettings() KongCodexContextSettings {
	return KongCodexContextSettings{ExpandContext: true, Models: []KongCodexContextModel{}}
}

// IsDefault 为真时目录与没有本功能时逐字节一致。
func (s KongCodexContextSettings) IsDefault() bool {
	return s.ExpandContext && len(s.Models) == 0
}

const (
	kongCodexContextMaxModels = 50
	kongCodexContextMaxTokens = 100_000_000
)

// Normalize 去掉模型名首尾空白并校验，不通过时返回 400。
func (s *KongCodexContextSettings) Normalize() error {
	invalid := func(message string) error {
		return infraerrors.BadRequest("CODEX_CONTEXT_INVALID", message)
	}
	if s.Models == nil {
		s.Models = []KongCodexContextModel{}
	}
	if len(s.Models) > kongCodexContextMaxModels {
		return invalid(fmt.Sprintf("Codex 按模型设置最多 %d 行", kongCodexContextMaxModels))
	}
	seen := make(map[string]struct{}, len(s.Models))
	for i := range s.Models {
		m := &s.Models[i]
		m.Model = strings.TrimSpace(m.Model)
		if m.Model == "" {
			return invalid("Codex 按模型设置里有一行没有填模型名")
		}
		if len(m.Model) > 200 || strings.ContainsFunc(m.Model, unicode.IsControl) {
			return invalid("Codex 按模型设置里的模型名太长或含有控制字符")
		}
		if _, dup := seen[m.Model]; dup {
			return invalid(fmt.Sprintf("Codex 按模型设置里模型 %s 重复", m.Model))
		}
		seen[m.Model] = struct{}{}
		if m.ContextWindow == nil && m.CompactLimit == nil {
			return invalid(fmt.Sprintf("Codex 按模型设置里 %s 的上下文窗口与自动压缩位置至少填一项", m.Model))
		}
		for _, v := range []*int64{m.ContextWindow, m.CompactLimit} {
			if v != nil && (*v <= 0 || *v > kongCodexContextMaxTokens) {
				return invalid(fmt.Sprintf("Codex 按模型设置里 %s 的数值必须是正整数（token）", m.Model))
			}
		}
	}
	return nil
}

func (s KongCodexContextSettings) modelRules() map[string]KongCodexContextModel {
	if len(s.Models) == 0 {
		return nil
	}
	rules := make(map[string]KongCodexContextModel, len(s.Models))
	for _, m := range s.Models {
		rules[m.Model] = m
	}
	return rules
}

// KongCodexContextRepository 是设置表的数据库访问。
type KongCodexContextRepository interface {
	// GetKongCodexContext 读一把 key 的设置；没有行时返回 nil。
	GetKongCodexContext(ctx context.Context, apiKeyID int64) (*KongCodexContextSettings, error)
	// SaveKongCodexContext 保存；默认设置等于删除这一行。
	SaveKongCodexContext(ctx context.Context, apiKeyID int64, settings KongCodexContextSettings) error
}

const (
	// 目录存档冷启动的前台预算是 2.5 秒，本机代理 3 秒没回就给旧目录，读设置只能占余下的一小段。
	kongCodexContextReadTimeout = 300 * time.Millisecond
	kongCodexContextSaveTimeout = 5 * time.Second
	// 没按时返回的查询在后台等驱动结束，同时最多这么多个；满了就直接按读取失败处理。
	kongCodexContextMaxPendingReads = 8
)

var errKongCodexContextReadsBusy = errors.New("没结束的设置查询太多")

// KongCodexContextStore 读写设置，并记住每把 key 上一次成功读到的结果，供读取出错时沿用。
type KongCodexContextStore struct {
	repo    KongCodexContextRepository
	pending chan struct{}

	mu       sync.Mutex
	saving   map[int64]chan struct{} // 同一把 key 的保存串行，记住结果的次序才与写库一致
	lastGood map[int64]KongCodexContextSettings
	saves    map[int64]uint64 // 每把 key 保存成功的次数：保存之前就开始的读取不再改记住的结果
	degraded map[int64]struct{}
}

// NewKongCodexContextStore 创建设置的读写入口。
func NewKongCodexContextStore(repo KongCodexContextRepository) *KongCodexContextStore {
	return &KongCodexContextStore{
		repo:     repo,
		pending:  make(chan struct{}, kongCodexContextMaxPendingReads),
		saving:   make(map[int64]chan struct{}),
		lastGood: make(map[int64]KongCodexContextSettings),
		saves:    make(map[int64]uint64),
		degraded: make(map[int64]struct{}),
	}
}

// Get 读当前设置；没有行时返回默认设置。读取失败原样返回错误，给界面用。
func (s *KongCodexContextStore) Get(ctx context.Context, apiKeyID int64) (KongCodexContextSettings, error) {
	settings, err := s.repo.GetKongCodexContext(ctx, apiKeyID)
	if err != nil {
		return KongCodexContextSettings{}, err
	}
	if settings == nil {
		return KongDefaultCodexContextSettings(), nil
	}
	if settings.Models == nil {
		settings.Models = []KongCodexContextModel{}
	}
	return *settings, nil
}

// getWithin 等到 ctx 结束为止。驱动在连接静默失效时不会按 ctx 返回，所以查询放在独立协程里，没按时回来就不再等它。
func (s *KongCodexContextStore) getWithin(ctx context.Context, apiKeyID int64) (KongCodexContextSettings, error) {
	select {
	case s.pending <- struct{}{}:
	default:
		return KongCodexContextSettings{}, errKongCodexContextReadsBusy
	}
	type result struct {
		settings KongCodexContextSettings
		err      error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-s.pending }()
		settings, err := s.Get(ctx, apiKeyID)
		done <- result{settings, err}
	}()
	select {
	case r := <-done:
		return r.settings, r.err
	case <-ctx.Done():
		return KongCodexContextSettings{}, ctx.Err()
	}
}

// lockSaving 取这把 key 的保存权，最多等到 ctx 结束；别的 key 不受影响。
func (s *KongCodexContextStore) lockSaving(ctx context.Context, apiKeyID int64) (func(), error) {
	s.mu.Lock()
	turn, ok := s.saving[apiKeyID]
	if !ok {
		turn = make(chan struct{}, 1)
		s.saving[apiKeyID] = turn
	}
	s.mu.Unlock()
	select {
	case turn <- struct{}{}:
		return func() { <-turn }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Save 保存设置，成功后更新进程内记住的结果。调用方先用 Normalize 校验过。
func (s *KongCodexContextStore) Save(ctx context.Context, apiKeyID int64, settings KongCodexContextSettings) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), kongCodexContextSaveTimeout)
	defer cancel()
	release, err := s.lockSaving(ctx, apiKeyID)
	if err != nil {
		return err
	}
	defer release()
	if err := s.repo.SaveKongCodexContext(ctx, apiKeyID, settings); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saves[apiKeyID]++
	s.rememberLocked(apiKeyID, settings)
	return nil
}

// Resolve 给目录用：读取出错（含超时、内容解析不了）时沿用上一次成功读到的，从没读到过按默认处理，不返回错误。
func (s *KongCodexContextStore) Resolve(ctx context.Context, apiKeyID int64) KongCodexContextSettings {
	if s == nil || apiKeyID <= 0 {
		return KongDefaultCodexContextSettings()
	}
	s.mu.Lock()
	savesBefore := s.saves[apiKeyID]
	s.mu.Unlock()
	readCtx, cancel := context.WithTimeout(ctx, kongCodexContextReadTimeout)
	defer cancel()
	settings, err := s.getWithin(readCtx, apiKeyID)

	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		if s.saves[apiKeyID] == savesBefore {
			s.rememberLocked(apiKeyID, settings)
		}
		return settings
	}
	last, ok := s.lastGood[apiKeyID]
	if !ok {
		last = KongDefaultCodexContextSettings()
	}
	if ctx.Err() != nil { // 客户端已断开，不是设置读不到
		return last
	}
	s.degraded[apiKeyID] = struct{}{}
	slog.Error("codex 上下文设置读取失败，沿用上一次读到的；从没读到过时按默认", "api_key_id", apiKeyID, "read_before", ok, "error", err)
	return last
}

func (s *KongCodexContextStore) rememberLocked(apiKeyID int64, settings KongCodexContextSettings) {
	s.lastGood[apiKeyID] = settings
	if _, was := s.degraded[apiKeyID]; was {
		delete(s.degraded, apiKeyID)
		slog.Info("codex 上下文设置恢复可读", "api_key_id", apiKeyID)
	}
}

// SetKongCodexContext 接上设置的读取，未接时所有 key 都按默认处理。
func (s *OpenAIGatewayService) SetKongCodexContext(store *KongCodexContextStore) {
	if s != nil {
		s.kongCodexContext = store
	}
}
