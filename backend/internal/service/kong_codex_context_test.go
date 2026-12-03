//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const kongCodexContextManifest = `{"models":[
	{"slug":"gpt-6.2-astra","context_window":272000,"max_context_window":872000,"auto_compact_token_limit":null},
	{"slug":"gpt-6.2-sol","context_window":500000,"max_context_window":872000},
	{"slug":"has-limit","context_window":272000,"max_context_window":872000,"auto_compact_token_limit":200000},
	{"slug":"no-max","context_window":128000},
	{"slug":"no-window","max_context_window":872000},
	{"slug":"bare"}
]}`

func kongI64(v int64) *int64 { return &v }

// kongRaiseCodexContextWindowsBaseline 是没有按 key 设置时的抬窗口实现，原样留作独立期望：默认设置的输出要与它逐字节一致。
func kongRaiseCodexContextWindowsBaseline(body []byte, ratio float64) ([]byte, bool, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, false, fmt.Errorf("decode manifest: %w", err)
	}
	rawModels, ok := envelope["models"]
	if !ok {
		return body, false, nil
	}
	var models []json.RawMessage
	if err := json.Unmarshal(rawModels, &models); err != nil {
		return nil, false, fmt.Errorf("decode models array: %w", err)
	}

	changed := false
	for i, rawModel := range models {
		var model map[string]json.RawMessage
		if err := json.Unmarshal(rawModel, &model); err != nil || model == nil {
			continue
		}
		window, ok := kongJSONInt64(model["context_window"])
		if !ok {
			continue
		}
		maxWindow, ok := kongJSONInt64(model["max_context_window"])
		if !ok || maxWindow <= 0 {
			continue
		}
		// ratio ≤ 1 且 max 是整数，四舍五入不会越过 max。
		target := int64(math.Round(float64(maxWindow) * ratio))
		if target <= window {
			continue
		}
		model["context_window"] = json.RawMessage(strconv.FormatInt(target, 10))
		encoded, err := json.Marshal(model)
		if err != nil {
			return nil, false, fmt.Errorf("encode model: %w", err)
		}
		models[i] = encoded
		changed = true
	}
	if !changed {
		return body, false, nil
	}

	encodedModels, err := json.Marshal(models)
	if err != nil {
		return nil, false, fmt.Errorf("encode models array: %w", err)
	}
	envelope["models"] = encodedModels
	updated, err := json.Marshal(envelope)
	if err != nil {
		return nil, false, fmt.Errorf("encode manifest: %w", err)
	}
	return updated, true, nil
}

func kongCodexContextFields(t *testing.T, body []byte) map[string][2]any {
	t.Helper()
	var envelope struct {
		Models []map[string]any `json:"models"`
	}
	require.NoError(t, json.Unmarshal(body, &envelope))
	out := make(map[string][2]any, len(envelope.Models))
	for _, model := range envelope.Models {
		slug, ok := model["slug"].(string)
		require.True(t, ok)
		out[slug] = [2]any{model["context_window"], model["auto_compact_token_limit"]}
	}
	return out
}

func kongFinalizeFor(t *testing.T, ratio float64, settings KongCodexContextSettings) (*OpenAIModelsResponse, []byte) {
	t.Helper()
	original := []byte(kongCodexContextManifest)
	manifest := &OpenAIModelsResponse{Body: append([]byte(nil), original...), ETag: codexModelsManifestBodyETag(original)}
	kongFinalizeCodexModelsManifest(manifest, "", ratio, settings)
	require.False(t, manifest.NotModified)
	return manifest, original
}

func TestKongCodexContextLayers(t *testing.T) {
	// 关：整份目录原样，包括 ETag。
	off, original := kongFinalizeFor(t, 1, KongCodexContextSettings{ExpandContext: false})
	require.Equal(t, original, off.Body)
	require.Equal(t, codexModelsManifestBodyETag(original), off.ETag)

	// 默认（开）：与只抬窗口的现行结果逐字节一致，比例照全局值。
	for _, ratio := range []float64{0, 0.7, 1} {
		on, _ := kongFinalizeFor(t, ratio, KongDefaultCodexContextSettings())
		want := original
		if ratio > 0 {
			raised, changed, err := kongRaiseCodexContextWindowsBaseline(original, ratio)
			require.NoError(t, err)
			require.True(t, changed)
			want = raised
		}
		require.Equal(t, string(want), string(on.Body), "ratio=%v", ratio)
		require.Equal(t, codexModelsManifestBodyETag(want), on.ETag)
	}

	// 按模型设置盖过前两层，窗口与压缩位置各自裁决。
	custom, _ := kongFinalizeFor(t, 1, KongCodexContextSettings{ExpandContext: true, Models: []KongCodexContextModel{
		{Model: "gpt-6.2-astra", CompactLimit: kongI64(244800)},
		{Model: "gpt-6.2-sol", ContextWindow: kongI64(400000), CompactLimit: kongI64(260000)},
		{Model: "has-limit", ContextWindow: kongI64(2000000)},
		{Model: "no-max", ContextWindow: kongI64(500000), CompactLimit: kongI64(90000)},
		{Model: "no-window", ContextWindow: kongI64(300000)},
		{Model: "bare", ContextWindow: kongI64(300000), CompactLimit: kongI64(100000)},
		{Model: "not-in-catalog", ContextWindow: kongI64(1000)},
	}})
	fields := kongCodexContextFields(t, custom.Body)
	require.Equal(t, [2]any{float64(872000), float64(244800)}, fields["gpt-6.2-astra"], "只设压缩位置时窗口照样抬高")
	require.Equal(t, [2]any{float64(400000), float64(260000)}, fields["gpt-6.2-sol"], "写死的窗口盖过抬高")
	require.Equal(t, [2]any{float64(872000), float64(200000)}, fields["has-limit"], "窗口超过上限取上限，目录自带的压缩位置保留")
	require.Equal(t, [2]any{float64(128000), float64(90000)}, fields["no-max"], "没有上限时不接受更大的窗口，压缩位置照写")
	require.Equal(t, [2]any{float64(300000), nil}, fields["no-window"], "有上限没有原窗口时可以写")
	require.Equal(t, [2]any{nil, float64(100000)}, fields["bare"], "两者都缺时不写窗口")

	smaller, _ := kongFinalizeFor(t, 0, KongCodexContextSettings{ExpandContext: false, Models: []KongCodexContextModel{
		{Model: "no-max", ContextWindow: kongI64(100000)},
	}})
	require.Equal(t, float64(100000), kongCodexContextFields(t, smaller.Body)["no-max"][0])
	require.Equal(t, float64(272000), kongCodexContextFields(t, smaller.Body)["gpt-6.2-astra"][0], "没列的模型用前两层")
}

func TestKongCodexContextETagFollowsBody(t *testing.T) {
	on, _ := kongFinalizeFor(t, 1, KongDefaultCodexContextSettings())
	off, original := kongFinalizeFor(t, 1, KongCodexContextSettings{ExpandContext: false})
	require.NotEqual(t, on.ETag, off.ETag)

	finalize := func(inm string) *OpenAIModelsResponse {
		manifest := &OpenAIModelsResponse{Body: append([]byte(nil), original...), ETag: codexModelsManifestBodyETag(original)}
		kongFinalizeCodexModelsManifest(manifest, inm, 1, KongCodexContextSettings{ExpandContext: false})
		return manifest
	}
	require.False(t, finalize(on.ETag).NotModified, "改了设置后带旧 ETag 的客户端要拿到新正文")
	require.True(t, finalize(off.ETag).NotModified)
}

func TestKongCodexContextNormalize(t *testing.T) {
	ok := KongCodexContextSettings{Models: []KongCodexContextModel{{Model: " gpt-6.2-sol ", CompactLimit: kongI64(1)}}}
	require.NoError(t, ok.Normalize())
	require.Equal(t, "gpt-6.2-sol", ok.Models[0].Model)

	empty := KongCodexContextSettings{ExpandContext: true}
	require.NoError(t, empty.Normalize())
	require.NotNil(t, empty.Models)
	require.True(t, empty.IsDefault())

	for name, models := range map[string][]KongCodexContextModel{
		"空模型名": {{Model: "  ", CompactLimit: kongI64(1)}},
		"重复":   {{Model: "a", CompactLimit: kongI64(1)}, {Model: "a ", ContextWindow: kongI64(1)}},
		"都没填":  {{Model: "a"}},
		"零":    {{Model: "a", ContextWindow: kongI64(0)}},
		"负数":   {{Model: "a", CompactLimit: kongI64(-1)}},
		"过大":   {{Model: "a", CompactLimit: kongI64(kongCodexContextMaxTokens + 1)}},
		"控制字符": {{Model: "a\x00b", CompactLimit: kongI64(1)}},
		"行数过多": make([]KongCodexContextModel, kongCodexContextMaxModels+1),
	} {
		settings := KongCodexContextSettings{Models: models}
		require.Error(t, settings.Normalize(), name)
	}
}

type kongCodexContextRepoStub struct {
	rows map[int64]KongCodexContextSettings
	err  error
}

func (r *kongCodexContextRepoStub) GetKongCodexContext(_ context.Context, id int64) (*KongCodexContextSettings, error) {
	if r.err != nil {
		return nil, r.err
	}
	if row, ok := r.rows[id]; ok {
		return &row, nil
	}
	return nil, nil
}

func (r *kongCodexContextRepoStub) SaveKongCodexContext(_ context.Context, id int64, settings KongCodexContextSettings) error {
	if r.err != nil {
		return r.err
	}
	r.rows[id] = settings
	return nil
}

func TestKongCodexContextStoreResolve(t *testing.T) {
	ctx := context.Background()
	repo := &kongCodexContextRepoStub{rows: map[int64]KongCodexContextSettings{16: {ExpandContext: false}}}
	store := NewKongCodexContextStore(repo)

	require.False(t, store.Resolve(ctx, 16).ExpandContext)
	require.True(t, store.Resolve(ctx, 13).IsDefault(), "没有行就是默认")

	repo.err = errors.New("db down")
	require.False(t, store.Resolve(ctx, 16).ExpandContext, "读取出错沿用上一次读到的")
	require.True(t, store.Resolve(ctx, 13).IsDefault())
	require.True(t, store.Resolve(ctx, 99).IsDefault(), "从没读到过按默认")
	require.Error(t, store.Save(ctx, 16, KongDefaultCodexContextSettings()))
	require.False(t, store.Resolve(ctx, 16).ExpandContext, "保存失败不改记住的结果")

	repo.err = nil
	require.NoError(t, store.Save(ctx, 16, KongDefaultCodexContextSettings()))
	repo.err = errors.New("db down again")
	require.True(t, store.Resolve(ctx, 16).IsDefault(), "保存成功后记住新设置")

	var none *KongCodexContextStore
	require.True(t, none.Resolve(ctx, 16).IsDefault())
}

// kongCodexContextGate 的读取先取值，再停在闸门上，放行后才返回。
type kongCodexContextGate struct {
	kongCodexContextRepoStub
	entered chan struct{}
	release chan struct{}
}

func (r *kongCodexContextGate) GetKongCodexContext(ctx context.Context, id int64) (*KongCodexContextSettings, error) {
	row, err := r.kongCodexContextRepoStub.GetKongCodexContext(ctx, id)
	r.entered <- struct{}{}
	<-r.release
	return row, err
}

func TestKongCodexContextStoreReadDoesNotUndoSave(t *testing.T) {
	repo := &kongCodexContextGate{
		kongCodexContextRepoStub: kongCodexContextRepoStub{rows: map[int64]KongCodexContextSettings{16: KongDefaultCodexContextSettings()}},
		entered:                  make(chan struct{}),
		release:                  make(chan struct{}),
	}
	store := NewKongCodexContextStore(repo)
	got := make(chan KongCodexContextSettings, 1)
	go func() { got <- store.Resolve(context.Background(), 16) }()
	<-repo.entered
	require.NoError(t, store.Save(context.Background(), 16, KongCodexContextSettings{ExpandContext: false}))
	close(repo.release)
	<-got

	store.mu.Lock()
	defer store.mu.Unlock()
	require.False(t, store.lastGood[16].ExpandContext, "保存之前开始的读取不改记住的结果")
}

// 查询不按 ctx 返回（连接静默失效）时，目录仍按时拿到设置；没结束的查询有上限。
func TestKongCodexContextStoreDoesNotWaitForStuckRead(t *testing.T) {
	repo := &kongCodexContextGate{
		kongCodexContextRepoStub: kongCodexContextRepoStub{rows: map[int64]KongCodexContextSettings{}},
		entered:                  make(chan struct{}, kongCodexContextMaxPendingReads+2),
		release:                  make(chan struct{}),
	}
	defer close(repo.release)
	store := NewKongCodexContextStore(repo)
	store.lastGood[16] = KongCodexContextSettings{ExpandContext: false}

	started := time.Now()
	require.False(t, store.Resolve(context.Background(), 16).ExpandContext)
	require.Less(t, time.Since(started), 5*kongCodexContextReadTimeout)

	for i := 1; i < kongCodexContextMaxPendingReads; i++ {
		store.Resolve(context.Background(), 16)
	}
	started = time.Now()
	require.False(t, store.Resolve(context.Background(), 16).ExpandContext)
	require.Less(t, time.Since(started), kongCodexContextReadTimeout, "没结束的查询满了就直接按失败处理")
}

func TestKongCodexContextStoreClientGoneIsNotDegraded(t *testing.T) {
	repo := &kongCodexContextRepoStub{rows: map[int64]KongCodexContextSettings{}, err: context.Canceled}
	store := NewKongCodexContextStore(repo)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.True(t, store.Resolve(ctx, 16).IsDefault())
	require.Empty(t, store.degraded)

	require.True(t, store.Resolve(context.Background(), 16).IsDefault())
	require.Contains(t, store.degraded, int64(16))
}

type kongCodexContextSaveGate struct {
	kongCodexContextRepoStub
	blockKey int64
	entered  chan struct{}
	release  chan struct{}
}

func (r *kongCodexContextSaveGate) SaveKongCodexContext(ctx context.Context, id int64, settings KongCodexContextSettings) error {
	if id == r.blockKey {
		r.entered <- struct{}{}
		<-r.release
	}
	return nil
}

func TestKongCodexContextStoreSavesAreSerializedPerKey(t *testing.T) {
	repo := &kongCodexContextSaveGate{blockKey: 16, entered: make(chan struct{}), release: make(chan struct{})}
	store := NewKongCodexContextStore(repo)
	done := make(chan error, 1)
	go func() { done <- store.Save(context.Background(), 16, KongCodexContextSettings{ExpandContext: false}) }()
	<-repo.entered

	require.NoError(t, store.Save(context.Background(), 13, KongCodexContextSettings{ExpandContext: false}), "别的 key 不等这把锁")

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := store.lockSaving(ctx, 16)
	require.ErrorIs(t, err, context.DeadlineExceeded, "同一把 key 等到时限为止，不再启动写入")

	close(repo.release)
	require.NoError(t, <-done)
	release, err := store.lockSaving(context.Background(), 16)
	require.NoError(t, err)
	release()
}
