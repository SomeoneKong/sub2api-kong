package handler

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// CodexModels serves the Codex models manifest for Codex clients.
//
// Codex CLI and the Codex desktop app refresh their model picker from
// GET {base_url}/models?client_version=... (custom provider mode) or
// GET /backend-api/codex/models (chatgpt_base_url mode). Both routes land
// here. Pinned discovery takes precedence over local account model mappings;
// when disabled, groups with explicit mappings are generated locally;
// otherwise ChatGPT manifests are proxied verbatim and custom API key manifests
// receive provider-compatibility normalization plus short-lived caching.
// When no upstream can serve /models (missing endpoint, 5xx, or an empty
// manifest), a local fallback manifest is generated instead of failing the
// request while the group still has a usable local model list (#5252).
func (h *OpenAIGatewayHandler) CodexModels(c *gin.Context) {
	kongStart := service.KongCodexCatalogNow() // [kong] 版本存档冷启动的前台预算从这里起算
	if c.Request.Context().Err() != nil {
		return
	}
	apiKey, ok := middleware2.GetAPIKeyFromContext(c)
	if !ok || apiKey.Group == nil {
		h.errorResponse(c, http.StatusUnauthorized, "invalid_request_error", "API key group is required")
		return
	}
	if apiKey.Group.Platform != service.PlatformOpenAI && apiKey.Group.Platform != service.PlatformComposite {
		h.errorResponse(c, http.StatusNotFound, "not_found_error", "Codex models manifest is only available for OpenAI and Composite groups")
		return
	}

	// [kong] 目录写出前还要折算上下文窗口，If-None-Match 只能对最终正文判定：
	// 下面的构建函数一律传空串，由 writeCodexModelsResponse 统一判 304。
	// 固定账号分支：开启后只用选定账号拉取 manifest，不经过调度器；
	// 全部不可用/全部失败时按 FallbackToScheduler 决定回退调度器或返回错误。
	if apiKey.Group.Platform == service.PlatformOpenAI &&
		apiKey.Group.CodexModelsManifestConfig.Enabled {
		pinnedManifest, pinnedAccount, pinnedErr := h.gatewayService.FetchPinnedCodexModelsManifest(
			c.Request.Context(),
			apiKey.Group,
			c.Query("client_version"),
		)
		if pinnedErr != nil {
			if c.Request.Context().Err() != nil {
				return
			}
			if !apiKey.Group.CodexModelsManifestConfig.FallbackToScheduler {
				if errors.Is(pinnedErr, service.ErrNoPinnedCodexModelsAccounts) {
					h.errorResponse(c, http.StatusServiceUnavailable, "upstream_error", "No available pinned OpenAI accounts")
					return
				}
				h.errorResponse(c, infraerrors.Code(pinnedErr), "upstream_error", infraerrors.Message(pinnedErr))
				return
			}
			// 回退开启：跌入下方调度器循环。
		} else {
			// 让 ops 错误日志携带实际拉取成功的首个固定账号。
			setOpsSelectedAccount(c, pinnedAccount.ID, pinnedAccount.Platform)
			if err := h.gatewayService.MergeGroupConfiguredCodexModels(c.Request.Context(), apiKey.Group, pinnedManifest, ""); err != nil {
				h.errorResponse(c, http.StatusInternalServerError, "api_error", "Failed to build Codex models manifest")
				return
			}
			if c.Request.Context().Err() != nil {
				return
			}
			h.writeCodexModelsResponse(c, apiKey.Group, pinnedManifest)
			return
		}
	}

	if !apiKey.Group.CodexModelsManifestConfig.Enabled {
		configuredManifest, configured, err := h.gatewayService.BuildGroupConfiguredCodexModelsManifest(
			c.Request.Context(),
			apiKey.Group,
			"",
		)
		if err != nil {
			if c.Request.Context().Err() != nil {
				return
			}
			h.errorResponse(c, http.StatusInternalServerError, "api_error", "Failed to build Codex models manifest")
			return
		}
		if configured {
			h.writeCodexModelsResponse(c, apiKey.Group, configuredManifest)
			return
		}
	}

	// [kong] 版本存档：选得出对外版本就直接写出；选不出时纳管账号的拉取也经它的准入（DESIGN-codex-catalog-consensus.md）
	kongCatalog, kongServed := h.kongServeCodexCatalog(c, apiKey.Group, kongStart)
	if kongServed {
		return
	}

	maxAccountSwitches := h.maxAccountSwitches
	if maxAccountSwitches <= 0 {
		maxAccountSwitches = 3
	}
	failedAccountIDs := make(map[int64]struct{})
	switchCount := 0
	var lastUpstreamErr error
	kongManaged := kongCatalog.ColdStarted() // [kong] 这次请求试过版本存档纳管的账号

	for {
		account, err := h.gatewayService.SelectAccountForModelWithExclusions(c.Request.Context(), apiKey.GroupID, "", "", failedAccountIDs)
		if err != nil {
			if c.Request.Context().Err() != nil {
				return
			}
			if lastUpstreamErr != nil {
				if !kongManaged && h.writeLocalCodexModelsFallback(c, apiKey.Group, lastUpstreamErr) { // [kong]
					return
				}
				h.errorResponse(c, infraerrors.Code(lastUpstreamErr), "upstream_error", infraerrors.Message(lastUpstreamErr))
				return
			}
			h.errorResponse(c, http.StatusServiceUnavailable, "upstream_error", "No available OpenAI accounts")
			return
		}
		// 让 ops 错误日志携带实际选中的上游账号，便于定位失效账号（#4544）。
		setOpsSelectedAccount(c, account.ID, account.Platform)

		// The client ETag represents the final group-specific body, so fetch the
		// source manifest before applying local filtering and alias metadata.
		kongManaged = kongManaged || kongCatalog.Manages(account)                                                                                          // [kong]
		manifest, kongExcluded, err := h.gatewayService.KongFetchCodexModelsManifest(c.Request.Context(), kongCatalog, account, c.Query("client_version")) // [kong]
		// [kong] 纳管账号冷却中又没有观测：排除后继续选号，不计换号次数
		if kongExcluded {
			failedAccountIDs[account.ID] = struct{}{}
			continue
		}
		if err != nil {
			if c.Request.Context().Err() != nil {
				return
			}
			if service.IsRetryableCodexModelsManifestError(err) {
				if switchCount < maxAccountSwitches {
					failedAccountIDs[account.ID] = struct{}{}
					switchCount++
					lastUpstreamErr = err
					continue
				}
				// All candidates failed (or the switch budget is exhausted): an
				// upstream without a usable /models endpoint must not break the
				// client model picker while the group can describe its models
				// locally (#5252).
				// [kong] 试过纳管账号就不用本地目录：它会顶掉客户端自己缓存的完整目录，报错则客户端继续用缓存
				if !kongManaged && h.writeLocalCodexModelsFallback(c, apiKey.Group, err) {
					return
				}
			}
			h.errorResponse(c, infraerrors.Code(err), "upstream_error", infraerrors.Message(err))
			return
		}
		if kongManaged && service.CodexModelsManifestIsEmpty(manifest.Body) { // [kong] 试过纳管账号：空目录同样报错，不顶掉客户端的缓存
			h.errorResponse(c, http.StatusBadGateway, "upstream_error", "Upstream returned an empty models manifest")
			return
		}
		// A 2xx manifest with no models is as unusable as a failed request for
		// Codex clients. Prefer the local catalog when one exists.
		if service.CodexModelsManifestIsEmpty(manifest.Body) && h.writeLocalCodexModelsFallback(c, apiKey.Group, errors.New("upstream returned an empty models manifest")) {
			return
		}
		if err := h.gatewayService.CompleteAPIKeyCodexModelsManifestForClient(manifest, account); err != nil {
			h.errorResponse(c, http.StatusInternalServerError, "api_error", "Failed to complete Codex models manifest")
			return
		}
		if err := service.ApplyPinnedCodexModelsMapping(manifest, account, apiKey.Group); err != nil {
			h.errorResponse(c, http.StatusInternalServerError, "api_error", "Failed to apply model mappings")
			return
		}
		if err := h.gatewayService.MergeGroupConfiguredCodexModels(c.Request.Context(), apiKey.Group, manifest, ""); err != nil {
			h.errorResponse(c, http.StatusInternalServerError, "api_error", "Failed to build Codex models manifest")
			return
		}
		if c.Request.Context().Err() != nil {
			return
		}

		h.writeCodexModelsResponse(c, apiKey.Group, manifest)
		return
	}
}

// writeLocalCodexModelsFallback writes a locally generated Codex manifest when
// the selected upstreams cannot serve /models. It reports false when the local
// model list is empty so the caller can preserve the original upstream error.
func (h *OpenAIGatewayHandler) writeLocalCodexModelsFallback(c *gin.Context, group *service.Group, upstreamErr error) bool {
	if h == nil || h.gatewayService == nil {
		return false
	}
	var groupID int64
	if group != nil {
		groupID = group.ID
	}
	reqLog := requestLogger(c, "handler.openai_gateway.codex_models", zap.Int64("group_id", groupID))
	manifest, configured, err := h.gatewayService.BuildLocalCodexModelsFallbackManifest(
		c.Request.Context(),
		group,
		"", // [kong] 由 writeCodexModelsResponse 判 304
	)
	if err != nil {
		reqLog.Warn("openai.codex_models_local_fallback_failed", zap.Error(err), zap.NamedError("upstream_error", upstreamErr))
		return false
	}
	if !configured || manifest == nil {
		return false
	}
	// The client gets a 200, so this is the only signal that the upstream
	// /models endpoint is unusable for the group.
	reqLog.Warn("openai.codex_models_local_fallback_served", zap.NamedError("upstream_error", upstreamErr))
	h.writeCodexModelsResponse(c, group, manifest)
	return true
}

// writeCodexModelsResponse writes the manifest response.
//
// [kong] 目录的唯一写出点：按这把 key 的上下文设置改写、按最终正文判 304 再写；读设置期间客户端断开就不再写。不登记
// ETag 的对应关系：对外目录由版本存档选出、又随 key 的设置不同，按分组换算会把对不上的 ETag 告诉客户端；不登记时
// codex.response.metadata 里的 x-models-etag 被去掉，客户端按自己的目录缓存时限刷新。
func (h *OpenAIGatewayHandler) writeCodexModelsResponse(c *gin.Context, _ *service.Group, manifest *service.OpenAIModelsResponse) {
	var apiKeyID int64
	if apiKey, ok := middleware2.GetAPIKeyFromContext(c); ok {
		apiKeyID = apiKey.ID
	}
	h.gatewayService.KongFinalizeCodexModelsManifest(c.Request.Context(), manifest, c.GetHeader("If-None-Match"), apiKeyID)
	if c.Request.Context().Err() != nil {
		return
	}
	writeOpenAIModelsResponse(c, manifest)
}
