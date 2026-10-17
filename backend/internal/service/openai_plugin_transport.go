package service

import "net/http"

func (s *OpenAIGatewayService) SetPluginManager(manager *PluginManager) {
	s.pluginManager = manager
}

// doOpenAIUpstream 是全部 OpenAI HTTP 上游发送的汇聚点。
//
// [kong] codex 票的观测挂在这里：发送前记下出站的 turn-state，拿到响应后记下上游下发的那张并收票
// （kong_codex_ticket_observe.go）。原生 WebSocket 的帧不经过这里，三条 WS 通路各自接入。
func (s *OpenAIGatewayService) doOpenAIUpstream(request *http.Request, proxyURL string, account *Account) (*http.Response, error) {
	observation := s.kongTicketObserver.BeforeHTTP(request, account)
	// [kong] 发往官方 ChatGPT 后端的请求体按 zstd 压缩（见 kong_openai_request_zstd.go）。
	response, err := s.kongSendOpenAIUpstreamCompressed(request, proxyURL, account)
	if err == nil {
		observation.AfterHTTP(response)
	}
	return response, err
}

// sendOpenAIUpstream 只在 OpenAI OAuth 能力绑定已启用时把真实请求交给插件。
// 插件返回标准 http.Response，响应解析、错误映射、SSE 和计费仍由现有核心链处理。
func (s *OpenAIGatewayService) sendOpenAIUpstream(request *http.Request, proxyURL string, account *Account) (*http.Response, error) {
	if s.pluginManager != nil {
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(request.Context(), request, proxyURL, account)
		if handled {
			kongCountPluginSend(request.Context(), account) // [kong] 逐请求字节数：插件发送只计次数
			return response, err
		}
	}
	kongPlainLen := request.ContentLength // [kong] 逐请求字节数要的明文长度，在压缩之前取
	// Compress only what goes over the wire, after every step that reads or
	// rewrites the body (including plugins) has run.
	if err := applyCodexRequestCompression(request, account); err != nil {
		return nil, err
	}
	return s.kongDoUpstreamCounted(request, proxyURL, account, kongPlainLen) // [kong] 逐请求字节数
}

// doOpenAIAccountTestUpstream 让 OpenAI OAuth 账号测试与真实转发使用同一插件路径。
// API Key 和未命中插件的账号保持各自原有的 HTTPUpstream 行为。
func (s *AccountTestService) doOpenAIAccountTestUpstream(
	request *http.Request,
	proxyURL string,
	account *Account,
	useTLSFallback bool,
) (*http.Response, error) {
	if s.pluginManager != nil {
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(request.Context(), request, proxyURL, account)
		if handled {
			return response, err
		}
	}
	if useTLSFallback {
		return s.httpUpstream.DoWithTLS(
			request,
			proxyURL,
			account.ID,
			account.Concurrency,
			s.tlsFPProfileService.ResolveTLSProfile(account),
		)
	}
	return s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
}
