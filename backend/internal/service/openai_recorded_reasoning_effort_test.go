//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestRecordedOpenAIReasoningEffort(t *testing.T) {
	update := func(effort string) string {
		return `{"type":"configuration_update","reasoning":{"effort":"` + effort + `"}}`
	}
	user := `{"role":"user","content":"hi"}`

	tests := []struct {
		name          string
		model         string
		top           string
		input         string
		wantForwarded string
		wantRequested string
	}{
		{"persistent mode", "gpt-6.3-astra", "disabled", user, "persistent", "persistent"},
		{"persistent mode on a dated snapshot", "gpt-6.3-astra-2026-12-11", "disabled", user, "persistent", "persistent"},
		{"disabled is not persistent on other models", "gpt-6.2-astra", "disabled", user, "", ""},
		{"latest update wins over the top-level effort", "gpt-6.3-astra", "low", user + "," + update("high") + "," + user + "," + update("medium"), "medium", "medium"},
		{"switch to persistent mid-session", "gpt-6.3-astra", "low", user + "," + update("disabled"), "persistent", "persistent"},
		{"switch away from persistent mid-session", "gpt-6.3-astra", "disabled", user + "," + update("high"), "high", "high"},
		// Unrecognized configuration_update does not shadow the active recognized top-level effort for forwarded usage,
		// while requested usage preserves the raw client update.
		{"update that is not persistent on other models", "gpt-6.2-astra", "low", user + "," + update("disabled"), "low", ""},
		{"plain effort", "gpt-6.2-sol", "xhigh", user, "xhigh", "xhigh"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := []byte(`{"model":"` + tt.model + `","input":[` + tt.input + `],"reasoning":{"effort":"` + tt.top + `"}}`)
			original := string(body)
			var decoded map[string]any
			require.NoError(t, json.Unmarshal(body, &decoded))

			checks := []struct {
				source string
				got    *string
				want   string
			}{
				{"body", extractOpenAIReasoningEffortFromBody(body, tt.model), tt.wantForwarded},
				{"view", extractOpenAIReasoningEffortFromView(newOpenAIRequestView(body), tt.model), tt.wantForwarded},
				{"map", extractOpenAIReasoningEffort(decoded, tt.model), tt.wantForwarded},
				{"requested", CanonicalRequestedReasoningEffort(body, tt.model), tt.wantRequested},
				{"requested (fields)", CanonicalRequestedReasoningEffortWithFields(body, tt.top, "", "", tt.model), tt.wantRequested},
				{"requested (map)", CanonicalRequestedReasoningEffortFromReqBody(decoded, tt.model), tt.wantRequested},
			}
			for _, c := range checks {
				if c.want == "" {
					require.Nil(t, c.got, c.source)
					continue
				}
				require.NotNil(t, c.got, c.source)
				require.Equal(t, c.want, *c.got, c.source)
			}
			require.Equal(t, original, string(body))
		})
	}
}

func TestOpenAIFirstOutputTimeoutTreatsPersistentAsHighEffort(t *testing.T) {
	svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{
		OpenAIFirstOutputTimeoutSeconds:           60,
		OpenAIHighEffortFirstOutputTimeoutSeconds: 600,
	}}}
	require.Equal(t, 600*time.Second, svc.openAIFirstOutputTimeout("persistent"))
	require.Equal(t, 60*time.Second, svc.openAIFirstOutputTimeout("low"))
}

func TestRecordedOpenAIReasoningEffortFallsBackFromBlankNestedEffort(t *testing.T) {
	body := []byte(`{"model":"gpt-6.3-astra","input":[],"reasoning":{"effort":" "},"reasoning_effort":"disabled"}`)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(body, &decoded))
	for source, got := range map[string]*string{
		"body": extractOpenAIReasoningEffortFromBody(body, "gpt-6.3-astra"),
		"view": extractOpenAIReasoningEffortFromView(newOpenAIRequestView(body), "gpt-6.3-astra"),
		"map":  extractOpenAIReasoningEffort(decoded, "gpt-6.3-astra"),
	} {
		require.NotNil(t, got, source)
		require.Equal(t, "persistent", *got, source)
	}
}

func TestWSPassthroughRequestedEffortUsesTheFrameModel(t *testing.T) {
	tests := []struct {
		name, session, frame string
		mapped               []string
		want                 string
	}{
		{"switch away from GPT-6.3", "gpt-6.3-astra", `{"model":"gpt-6.2-astra","reasoning":{"effort":"disabled"}}`, nil, ""},
		{"switch to GPT-6.3", "gpt-6.2-astra", `{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"}}`, nil, "persistent"},
		{"model omitted", "gpt-6.3-astra", `{"reasoning":{"effort":"disabled"}}`, nil, "persistent"},
		{"first frame with a channel alias", "public", `{"model":"public","reasoning":{"effort":"disabled"}}`, []string{"gpt-6.3-astra"}, "persistent"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			meta := &openAIWSPassthroughUsageMeta{sessionRequestModel: tt.session}
			meta.captureRequestedReasoningEffort([]byte(tt.frame), tt.mapped...)
			got := meta.requestedReasoningEffort.Load()
			if tt.want == "" {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, tt.want, *got)
		})
	}
}

func forwardForRecordedEffort(t *testing.T, account *Account, body, response string) (*OpenAIForwardResult, []byte) {
	t.Helper()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader([]byte(response))),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	result, err := svc.Forward(context.Background(), c, account, []byte(body))
	require.NoError(t, err)
	require.NotNil(t, result)
	return result, upstream.lastBody
}

// Chat has no counterpart for configuration_update, so the record follows the
// top-level effort that was actually sent.
func TestForwardResponsesViaChatRecordsTheSentEffort(t *testing.T) {
	result, sent := forwardForRecordedEffort(t, forceChatResponsesFallbackAccount(),
		`{"model":"gpt-5.4","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"high"}},{"role":"user","content":"hello"}],"stream":false}`,
		`{"id":"c","object":"chat.completion","model":"gpt-5.4","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	require.Equal(t, "low", gjson.GetBytes(sent, "reasoning_effort").String())
	require.NotNil(t, result.ReasoningEffort)
	require.Equal(t, "low", *result.ReasoningEffort)
}

// Passthrough forwards the body model and ignores the account's model mapping.
func TestForwardPassthroughReadsEffortForTheSentModel(t *testing.T) {
	account := &Account{
		ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key": "sk-test", "base_url": "https://api.openai.com/v1",
			"model_mapping": map[string]any{"gpt-6.3-astra": "gpt-5.4"},
		},
		Extra: map[string]any{"openai_passthrough": true},
	}
	for wire, want := range map[string]string{"max": "max", "disabled": "persistent"} {
		result, sent := forwardForRecordedEffort(t, account,
			`{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"role":"user","content":"hello"},{"type":"configuration_update","reasoning":{"effort":"`+wire+`"}}],"stream":false}`,
			`{"id":"r","object":"response","model":"gpt-6.3-astra","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)
		require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(sent, "model").String())
		require.Equal(t, wire, gjson.GetBytes(sent, "input.1.reasoning.effort").String())
		require.NotNil(t, result.ReasoningEffort, wire)
		require.Equal(t, want, *result.ReasoningEffort)
	}

	account.Credentials["model_mapping"] = map[string]any{"gpt-6.3-astra": "gpt-5.4-high"}
	result, _ := forwardForRecordedEffort(t, account,
		`{"model":"gpt-6.3-astra","input":[{"role":"user","content":"hello"}],"stream":false}`,
		`{"id":"r","object":"response","model":"gpt-6.3-astra","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)
	require.Nil(t, result.ReasoningEffort)
}

// Passthrough compact_model_mapping rewrites the outbound model, so the
// recorded effort must be interpreted under the mapped model (keeping "max" on
// GPT-6.3 instead of downgrading it to "xhigh" under legacy gpt-5.4).
func TestForwardPassthroughCompactMappingReadsEffortForMappedModel(t *testing.T) {
	account := &Account{
		ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key": "sk-test", "base_url": "https://api.openai.com/v1",
			"model_mapping":         map[string]any{"gpt-5.4": "gpt-6.3-astra"},
			"compact_model_mapping": map[string]any{"gpt-5.4": "gpt-6.3-astra"},
		},
		Extra: map[string]any{"openai_passthrough": true},
	}
	body := `{"model":"gpt-5.4","reasoning":{"effort":"max"},"input":[{"role":"user","content":"compact me"}],"stream":false}`
	response := `{"id":"r","object":"response","model":"gpt-6.3-astra","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader([]byte(response))),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	result, err := svc.Forward(context.Background(), c, account, []byte(body))
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(upstream.lastBody, "model").String())
	require.Equal(t, "max", gjson.GetBytes(upstream.lastBody, "reasoning.effort").String())
	require.NotNil(t, result.ReasoningEffort)
	require.Equal(t, "max", *result.ReasoningEffort)

	// Native v2 compaction keeps the full body (including thinking.type=enabled)
	// and retries on /v1/responses after replacing the model via compact_model_mapping.
	// The thinking fallback must follow the retried actual model, not model_mapping.
	for _, tc := range []struct {
		name           string
		ordinaryMapped string
		compactMapped  string
		wantEffort     string
	}{
		{"fallback_to_non_thinking_model", "glm-4.7", "gpt-6.3-astra", ""},
		{"fallback_to_thinking_model", "gpt-6.3-astra", "glm-4.7", "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acct := &Account{
				ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
				Credentials: map[string]any{
					"api_key": "sk-test", "base_url": "https://api.openai.com/v1",
					"model_mapping":         map[string]any{"gpt-5.4": tc.ordinaryMapped},
					"compact_model_mapping": map[string]any{"gpt-5.4": tc.compactMapped},
				},
				Extra: map[string]any{"openai_passthrough": true},
			}
			thinkingBody := `{"model":"gpt-5.4","stream":true,"thinking":{"type":"enabled"},"input":[{"type":"compaction_trigger","reason":"auto"},{"role":"user","content":"compact me"}]}`
			c2, _ := gin.CreateTestContext(httptest.NewRecorder())
			c2.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(thinkingBody))
			c2.Request.Header.Set("Content-Type", "application/json")
			MarkOpenAINativeCompactionV2(c2)

			errResp := &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","code":"model_not_found","message":"model not found"}}`)),
			}
			sseOK := "event: response.completed\n" +
				`data: {"type":"response.completed","response":{"id":"r2","object":"response","model":"` + tc.compactMapped + `","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n"
			okResp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sseOK)),
			}
			upstream2 := &httpUpstreamRecorder{responses: []*http.Response{errResp, okResp}}
			svc2 := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream2}
			result2, err := svc2.Forward(context.Background(), c2, acct, []byte(thinkingBody))
			require.NoError(t, err)
			require.NotNil(t, result2)
			require.Len(t, upstream2.requests, 2)
			require.Len(t, upstream2.bodies, 2)
			require.Equal(t, "/v1/responses", upstream2.requests[1].URL.Path)
			require.Equal(t, tc.compactMapped, gjson.GetBytes(upstream2.bodies[1], "model").String())
			require.Equal(t, "enabled", gjson.GetBytes(upstream2.bodies[0], "thinking.type").String())
			require.Equal(t, "enabled", gjson.GetBytes(upstream2.bodies[1], "thinking.type").String())
			if tc.wantEffort == "" {
				require.Nil(t, result2.ReasoningEffort)
			} else {
				require.NotNil(t, result2.ReasoningEffort)
				require.Equal(t, tc.wantEffort, *result2.ReasoningEffort)
			}
		})
	}
}
