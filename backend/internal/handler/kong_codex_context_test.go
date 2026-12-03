//go:build unit

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type kongCodexContextKeyRepo struct {
	service.APIKeyRepository
	key     service.APIKey
	updates int
}

func (r *kongCodexContextKeyRepo) GetByID(_ context.Context, id int64) (*service.APIKey, error) {
	if id != r.key.ID {
		return nil, service.ErrAPIKeyNotFound
	}
	clone := r.key
	return &clone, nil
}

func (r *kongCodexContextKeyRepo) Update(_ context.Context, _ *service.APIKey, _ service.APIKeyUpdateFields) error {
	r.updates++
	return nil
}

type kongCodexContextSettingsRepo struct {
	rows  map[int64]service.KongCodexContextSettings
	err   error
	saves int
}

func (r *kongCodexContextSettingsRepo) GetKongCodexContext(_ context.Context, id int64) (*service.KongCodexContextSettings, error) {
	if r.err != nil {
		return nil, r.err
	}
	if row, ok := r.rows[id]; ok {
		return &row, nil
	}
	return nil, nil
}

func (r *kongCodexContextSettingsRepo) SaveKongCodexContext(_ context.Context, id int64, settings service.KongCodexContextSettings) error {
	if r.err != nil {
		return r.err
	}
	r.saves++
	r.rows[id] = settings
	return nil
}

func newKongCodexContextHandler() (*APIKeyHandler, *kongCodexContextKeyRepo, *kongCodexContextSettingsRepo) {
	keys := &kongCodexContextKeyRepo{key: service.APIKey{ID: 16, UserID: 1, Name: "macmini", Status: service.StatusActive}}
	settings := &kongCodexContextSettingsRepo{rows: map[int64]service.KongCodexContextSettings{}}
	h := NewAPIKeyHandler(service.NewAPIKeyService(keys, nil, nil, nil, nil, nil, &config.Config{}))
	h.SetKongCodexContext(service.NewKongCodexContextStore(settings))
	return h, keys, settings
}

func kongCodexContextCall(handler gin.HandlerFunc, method, id, body string, userID int64) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(method, "/api/v1/keys/"+id, bytes.NewBufferString(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = gin.Params{{Key: "id", Value: id}}
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: userID})
	handler(c)
	return recorder
}

func TestKongCodexContextUpdate(t *testing.T) {
	h, keys, settings := newKongCodexContextHandler()

	// 不带字段：只改 key，不碰设置。
	recorder := kongCodexContextCall(h.Update, http.MethodPut, "16", `{"name":"a"}`, 1)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Equal(t, 1, keys.updates)
	require.Zero(t, settings.saves)

	// 设置不合法：整份拒绝，key 也不改。
	recorder = kongCodexContextCall(h.Update, http.MethodPut, "16", `{"name":"b","codex_context":{"models":[{"model":"x"}]}}`, 1)
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Equal(t, 1, keys.updates)
	require.Zero(t, settings.saves)

	// key 的其他字段不合法：设置也不写。
	recorder = kongCodexContextCall(h.Update, http.MethodPut, "16", `{"ip_whitelist":["not-an-ip"],"codex_context":{"expand_context":false}}`, 1)
	require.GreaterOrEqual(t, recorder.Code, 400)
	require.Equal(t, 1, keys.updates)
	require.Zero(t, settings.saves)

	// 别人的 key：两边都不改。
	recorder = kongCodexContextCall(h.Update, http.MethodPut, "16", `{"codex_context":{"expand_context":false}}`, 2)
	require.GreaterOrEqual(t, recorder.Code, 400)
	require.Zero(t, settings.saves)

	recorder = kongCodexContextCall(h.Update, http.MethodPut, "16", `{"codex_context":{"expand_context":false}}`, 1)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.False(t, settings.rows[16].ExpandContext)

	// 漏写 expand_context 按开处理。
	recorder = kongCodexContextCall(h.Update, http.MethodPut, "16", `{"codex_context":{"models":[{"model":"m","compact_limit":5}]}}`, 1)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.True(t, settings.rows[16].ExpandContext)

	// 写设置失败：报错并说明 key 的其他部分已保存。
	settings.err = errors.New("db down")
	before := keys.updates
	recorder = kongCodexContextCall(h.Update, http.MethodPut, "16", `{"codex_context":{"expand_context":false}}`, 1)
	require.Equal(t, http.StatusInternalServerError, recorder.Code)
	require.Contains(t, recorder.Body.String(), "CODEX_CONTEXT_SAVE_FAILED")
	require.Equal(t, before+1, keys.updates)
}

func TestKongCodexContextCreateResponse(t *testing.T) {
	h, _, settings := newKongCodexContextHandler()
	key := &dto.APIKey{ID: 30, Name: "new"}
	off := &service.KongCodexContextSettings{ExpandContext: false}

	require.Same(t, key, h.kongCreatedAPIKeyResponse(context.Background(), key, nil))
	def := service.KongDefaultCodexContextSettings()
	require.Same(t, key, h.kongCreatedAPIKeyResponse(context.Background(), key, &def), "默认设置不写库")
	require.Zero(t, settings.saves)

	require.Same(t, key, h.kongCreatedAPIKeyResponse(context.Background(), key, off))
	require.False(t, settings.rows[30].ExpandContext)

	settings.err = errors.New("db down")
	raw, err := json.Marshal(h.kongCreatedAPIKeyResponse(context.Background(), key, off))
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(raw, &fields))
	require.Equal(t, float64(30), fields["id"], "key 已建好，照常返回")
	require.Equal(t, true, fields["codex_context_not_saved"])
}

func TestKongCodexContextRead(t *testing.T) {
	h, _, settings := newKongCodexContextHandler()

	recorder := kongCodexContextCall(h.KongCodexContext, http.MethodGet, "16", "", 1)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Body.String(), `"expand_context":true`)
	require.Contains(t, recorder.Body.String(), `"models":[]`)

	require.Equal(t, http.StatusNotFound, kongCodexContextCall(h.KongCodexContext, http.MethodGet, "16", "", 2).Code, "不能读别人的 key")

	settings.err = errors.New("db down")
	require.Equal(t, http.StatusInternalServerError, kongCodexContextCall(h.KongCodexContext, http.MethodGet, "16", "", 1).Code)
}
