package handler

import (
	"context"
	"log/slog"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// key 的 Codex 上下文设置随新建、更新 key 的请求一起保存（DESIGN-codex-compact-limit.md §3.4）：请求里不带这个字段
// 就不改；先校验，再走 key 原有的保存，最后写这项设置，所以 key 其他字段不合法时这项也不会被改。

// SetKongCodexContext 接上设置的读写，未接时请求里带了这个字段会被拒绝。
func (h *APIKeyHandler) SetKongCodexContext(store *service.KongCodexContextStore) {
	if h != nil {
		h.kongCodexContext = store
	}
}

// kongCheckCodexContext 校验请求里带的设置；没带时什么都不做。
func (h *APIKeyHandler) kongCheckCodexContext(settings *service.KongCodexContextSettings) error {
	if settings == nil {
		return nil
	}
	if h.kongCodexContext == nil {
		return infraerrors.ServiceUnavailable("CODEX_CONTEXT_UNAVAILABLE", "Codex 上下文设置不可用")
	}
	return settings.Normalize()
}

// kongSaveUpdatedCodexContext 在 key 的其他字段已保存之后写设置。
func (h *APIKeyHandler) kongSaveUpdatedCodexContext(ctx context.Context, keyID int64, settings *service.KongCodexContextSettings) error {
	if settings == nil {
		return nil
	}
	if err := h.kongCodexContext.Save(ctx, keyID, *settings); err != nil {
		slog.Error("codex 上下文设置保存失败", "api_key_id", keyID, "error", err)
		return infraerrors.InternalServer("CODEX_CONTEXT_SAVE_FAILED", "key 的其他设置已保存，Codex 客户端的上下文设置没保存，请再保存一次")
	}
	return nil
}

// kongCreatedAPIKey 是新建 key 的响应：key 已经建好，设置没写成时带上标记而不是报错，免得客户端重试时重复建 key。
type kongCreatedAPIKey struct {
	*dto.APIKey
	CodexContextNotSaved bool `json:"codex_context_not_saved,omitempty"`
}

func (h *APIKeyHandler) kongCreatedAPIKeyResponse(ctx context.Context, key *dto.APIKey, settings *service.KongCodexContextSettings) any {
	if settings == nil || settings.IsDefault() || key == nil {
		return key
	}
	if err := h.kongCodexContext.Save(ctx, key.ID, *settings); err != nil {
		slog.Error("codex 上下文设置保存失败（新建 key）", "api_key_id", key.ID, "error", err)
		return kongCreatedAPIKey{APIKey: key, CodexContextNotSaved: true}
	}
	return key
}

// KongCodexContext 返回自己某把 key 的 Codex 上下文设置，没有设置过时返回默认设置。
// GET /api/v1/keys/:id/codex-context
func (h *APIKeyHandler) KongCodexContext(c *gin.Context) {
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "User not authenticated")
		return
	}
	keyID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid key ID")
		return
	}
	if h.kongCodexContext == nil {
		response.ErrorFrom(c, infraerrors.ServiceUnavailable("CODEX_CONTEXT_UNAVAILABLE", "Codex 上下文设置不可用"))
		return
	}
	key, err := h.apiKeyService.GetByID(c.Request.Context(), keyID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	if key.UserID != subject.UserID {
		response.NotFound(c, "API key not found")
		return
	}
	settings, err := h.kongCodexContext.Get(c.Request.Context(), keyID)
	if err != nil {
		slog.Error("codex 上下文设置读取失败（编辑 key）", "api_key_id", keyID, "error", err)
		response.ErrorFrom(c, infraerrors.InternalServer("CODEX_CONTEXT_READ_FAILED", "Codex 客户端的上下文设置读取失败"))
		return
	}
	response.Success(c, settings)
}
