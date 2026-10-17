//go:build unit

package service

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openaivideo"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// kongCountedVideoUpstream 包装 scriptedVideoUpstream，按真实 http_upstream.go 路径对响应体挂下行字节计数。
type kongCountedVideoUpstream struct {
	inner *scriptedVideoUpstream
}

func (u *kongCountedVideoUpstream) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	resp, err := u.inner.Do(req, proxyURL, accountID, accountConcurrency)
	if err == nil && resp != nil {
		KongCountUpstreamResponseBody(req.Context(), resp)
	}
	return resp, err
}

func (u *kongCountedVideoUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

func TestKongVideoReadBridgeCountsUpstreamBytes(t *testing.T) {
	gin.SetMode(gin.TestMode)

	videoBytes := testVideoMP4Bytes()
	const stagedFileID = "file-aabbccddeeff001122334455"
	const remoteFileID = "file_remote_codex_bytes"
	var codexTurn int

	inner := &scriptedVideoUpstream{}
	inner.handler = func(req *http.Request, body []byte, _ int) (*http.Response, error) {
		switch {
		case req.Method == http.MethodPost && req.URL.String() == "https://chatgpt.com/backend-api/files":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(
					`{"status":"success","file_id":"` + remoteFileID + `","upload_url":"https://upload.blob.core.windows.net/videos/clip.mp4?sig=token"}`,
				)),
			}, nil
		case req.Method == http.MethodPut && req.URL.Host == "upload.blob.core.windows.net":
			return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
		case req.Method == http.MethodPost && req.URL.String() == "https://chatgpt.com/backend-api/files/"+remoteFileID+"/uploaded":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"status":"success","download_url":"https://files.oaiusercontent.com/clip.mp4"}`)),
			}, nil
		case req.Method == http.MethodPost && req.URL.String() == chatgptCodexURL:
			codexTurn++
			if codexTurn == 1 {
				sse := "event: response.completed\n" +
					`data: {"type":"response.completed","response":{"id":"resp_turn_1","object":"response","status":"completed","model":"gpt-5.4","output":[{"id":"fc_1","type":"function_call","call_id":"call_vr_1","name":"video_read","arguments":"{\"start\":0,\"end\":2,\"fps\":1}"}],"usage":{"input_tokens":110,"output_tokens":30,"total_tokens":140}}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}, "X-Request-Id": []string{"req-turn-1"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			}
			sse := "event: response.completed\n" +
				`data: {"type":"response.completed","response":{"id":"resp_turn_2","object":"response","status":"completed","model":"gpt-5.4","output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Two frames verified."}]}],"usage":{"input_tokens":240,"output_tokens":45,"total_tokens":285}}}` + "\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}, "X-Request-Id": []string{"req-turn-2"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		case req.URL.String() == "https://chatgpt.com/backend-api/ps/mcp":
			if req.Method == http.MethodDelete {
				return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			switch gjson.GetBytes(body, "method").String() {
			case "initialize":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}, "Mcp-Session-Id": []string{"mcp-sess-bytes"}},
					Body:       io.NopCloser(strings.NewReader(`{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":"2025-06-18"}}`)),
				}, nil
			case "notifications/initialized":
				return &http.Response{StatusCode: http.StatusAccepted, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			case "tools/call":
				raw, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0", "id": 1,
					"result": map[string]any{
						"isError": false,
						"content": []map[string]any{
							{"type": "text", "text": "Frame at 0.00s:"},
							{"type": "image", "mimeType": "image/png", "data": testVideoFrameBase64},
						},
					},
				})
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
			}
		}
		t.Fatalf("unexpected upstream call: %s %s", req.Method, req.URL.String())
		return nil, nil
	}

	cfg := &config.Config{}
	cfg.Gateway.CodexVideoReadBridgeEnabled = true
	svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: &kongCountedVideoUpstream{inner: inner}}
	account := &Account{
		ID: 77, Name: "codex-oauth", Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: true, Concurrency: 2,
		Credentials: map[string]any{"access_token": "oauth-secret-token", "chatgpt_account_id": "acct_codex_77"},
	}
	reqBody := []byte(`{"model":"gpt-5.4","tools":[{"type":"video_read","execution":"server"}],"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Inspect."},{"type":"input_video_reference","execution":"server","file_id":"` + stagedFileID + `"}]}]}`)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	ctx := WithKongRequestBytes(req.Context(), NewKongRequestBytes())
	KongRecordRequestBodyLen(ctx, len(reqBody))
	ctx = openaivideo.WithFile(ctx, stagedFileID, videoBytes)
	c.Request = req.WithContext(ctx)

	result, err := svc.Forward(ctx, c, account, reqBody)
	require.NoError(t, err)
	require.NotNil(t, result)

	var expectedUp int64
	for _, captured := range inner.snapshot() {
		expectedUp += int64(len(captured.body))
	}
	require.Greater(t, expectedUp, int64(0))

	KongMergeRequestBytes(ctx, result, account, rec.Body.Len())
	require.NotNil(t, result.KongRequestFeatures)
	require.NotNil(t, result.KongRequestFeatures.Bytes)
	b := result.KongRequestFeatures.Bytes
	require.Equal(t, int64(9), b.Sends)
	require.Equal(t, expectedUp, b.Up)
	require.Equal(t, expectedUp, b.UpWire)
	require.Greater(t, b.Down, int64(0))
}

func TestKongVideoReadDeliveredTurnStateProvenance(t *testing.T) {
	gin.SetMode(gin.TestMode)

	videoBytes := testVideoMP4Bytes()
	const stagedFileID = "file-aabbccddeeff001122334466"
	const remoteFileID = "file_remote_codex_ts"
	var codexTurn int

	inner := &scriptedVideoUpstream{}
	inner.handler = func(req *http.Request, body []byte, _ int) (*http.Response, error) {
		switch {
		case req.Method == http.MethodPost && req.URL.String() == "https://chatgpt.com/backend-api/files":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(
					`{"status":"success","file_id":"` + remoteFileID + `","upload_url":"https://upload.blob.core.windows.net/videos/clip.mp4?sig=token"}`,
				)),
			}, nil
		case req.Method == http.MethodPut && req.URL.Host == "upload.blob.core.windows.net":
			return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
		case req.Method == http.MethodPost && req.URL.String() == "https://chatgpt.com/backend-api/files/"+remoteFileID+"/uploaded":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"status":"success","download_url":"https://files.oaiusercontent.com/clip.mp4"}`)),
			}, nil
		case req.Method == http.MethodPost && req.URL.String() == chatgptCodexURL:
			codexTurn++
			if codexTurn == 1 {
				// 内部第一轮下发的票未交付给客户端，不应被登记。
				sse := "event: response.completed\n" +
					`data: {"type":"response.completed","response":{"id":"resp_turn_1","object":"response","status":"completed","model":"gpt-5.4","output":[{"id":"fc_1","type":"function_call","call_id":"call_vr_1","name":"video_read","arguments":"{\"start\":0,\"end\":2,\"fps\":1}"}],"usage":{"input_tokens":110,"output_tokens":30,"total_tokens":140}}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type":       []string{"text/event-stream; charset=utf-8"},
						"X-Codex-Turn-State": []string{"ts-internal-turn1"},
					},
					Body: io.NopCloser(strings.NewReader(sse)),
				}, nil
			}
			sse := "event: response.completed\n" +
				`data: {"type":"response.completed","response":{"id":"resp_turn_2","object":"response","status":"completed","model":"gpt-5.4","output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Done."}]}],"usage":{"input_tokens":240,"output_tokens":45,"total_tokens":285}}}` + "\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type":       []string{"text/event-stream; charset=utf-8"},
					"X-Codex-Turn-State": []string{"ts-delivered-turn2-a", "ts-delivered-turn2-b"},
				},
				Body: io.NopCloser(strings.NewReader(sse)),
			}, nil
		case req.URL.String() == "https://chatgpt.com/backend-api/ps/mcp":
			if req.Method == http.MethodDelete {
				return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			switch gjson.GetBytes(body, "method").String() {
			case "initialize":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}, "Mcp-Session-Id": []string{"mcp-sess-ts"}},
					Body:       io.NopCloser(strings.NewReader(`{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":"2025-06-18"}}`)),
				}, nil
			case "notifications/initialized":
				return &http.Response{StatusCode: http.StatusAccepted, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			case "tools/call":
				raw, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0", "id": 1,
					"result": map[string]any{
						"isError": false,
						"content": []map[string]any{
							{"type": "image", "mimeType": "image/png", "data": testVideoFrameBase64},
						},
					},
				})
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
			}
		}
		t.Fatalf("unexpected upstream call: %s %s", req.Method, req.URL.String())
		return nil, nil
	}

	cfg := &config.Config{}
	cfg.Gateway.CodexVideoReadBridgeEnabled = true
	filter := responseheaders.CompileHeaderFilter(config.ResponseHeaderConfig{
		Enabled:           true,
		AdditionalAllowed: []string{openAICodexTurnStateHeader},
	})
	svc := &OpenAIGatewayService{
		cfg:                  cfg,
		httpUpstream:         inner,
		responseHeaderFilter: filter,
	}
	accountA := &Account{
		ID: 77, Name: "codex-a", Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: true, Concurrency: 2,
		Credentials: map[string]any{"access_token": "tok-a", "chatgpt_account_id": "acct_a"},
	}
	accountB := &Account{
		ID: 88, Name: "codex-b", Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: true, Concurrency: 2,
		Credentials: map[string]any{"access_token": "tok-b", "chatgpt_account_id": "acct_b"},
	}
	reqBody := []byte(`{"model":"gpt-5.4","tools":[{"type":"video_read","execution":"server"}],"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Inspect."},{"type":"input_video_reference","execution":"server","file_id":"` + stagedFileID + `"}]}]}`)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Session_id", "video-sess-1")
	ctx := openaivideo.WithFile(req.Context(), stagedFileID, videoBytes)
	c.Request = req.WithContext(ctx)

	_, err := svc.Forward(ctx, c, accountA, reqBody)
	require.NoError(t, err)
	require.Equal(t, []string{"ts-delivered-turn2-a", "ts-delivered-turn2-b"}, rec.Header().Values("X-Codex-Turn-State"))

	// 同一会话回带已交付的多值票据：任一值留在账号 A 保留，换到账号 B 必须识别为外源并剥离。
	for _, ts := range []string{"ts-delivered-turn2-a", "ts-delivered-turn2-b"} {
		require.False(t, svc.openAICodexTurnStateIsForeign(c, accountA, ts), ts)
		require.True(t, svc.openAICodexTurnStateIsForeign(c, accountB, ts), ts)
	}
	// 内部第 1 轮未交付给客户端的 T1 未污染溯源表。
	require.False(t, svc.openAICodexTurnStateIsForeign(c, accountB, "ts-internal-turn1"))
}
