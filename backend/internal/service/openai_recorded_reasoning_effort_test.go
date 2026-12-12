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
		name  string
		model string
		top   string
		input string
		want  string
	}{
		{"persistent mode", "gpt-6.3-astra", "disabled", user, "persistent"},
		{"persistent mode on a dated snapshot", "gpt-6.3-astra-2026-12-11", "disabled", user, "persistent"},
		{"disabled is not persistent on other models", "gpt-6.2-astra", "disabled", user, ""},
		{"latest update wins over the top-level effort", "gpt-6.3-astra", "low", user + "," + update("high") + "," + user + "," + update("medium"), "medium"},
		{"switch to persistent mid-session", "gpt-6.3-astra", "low", user + "," + update("disabled"), "persistent"},
		{"switch away from persistent mid-session", "gpt-6.3-astra", "disabled", user + "," + update("high"), "high"},
		{"update that is not persistent on other models", "gpt-6.2-astra", "low", user + "," + update("disabled"), ""},
		{"plain effort", "gpt-6.2-sol", "xhigh", user, "xhigh"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := []byte(`{"model":"` + tt.model + `","input":[` + tt.input + `],"reasoning":{"effort":"` + tt.top + `"}}`)
			original := string(body)
			var decoded map[string]any
			require.NoError(t, json.Unmarshal(body, &decoded))

			got := map[string]*string{
				"body":               extractOpenAIReasoningEffortFromBody(body, tt.model),
				"view":               extractOpenAIReasoningEffortFromView(newOpenAIRequestView(body), tt.model),
				"map":                extractOpenAIReasoningEffort(decoded, tt.model),
				"requested":          CanonicalRequestedReasoningEffort(body, tt.model),
				"requested (fields)": CanonicalRequestedReasoningEffortWithFields(body, tt.top, "", "", tt.model),
				"requested (map)":    CanonicalRequestedReasoningEffortFromReqBody(decoded, tt.model),
			}
			for source, effort := range got {
				if tt.want == "" {
					require.Nil(t, effort, source)
					continue
				}
				require.NotNil(t, effort, source)
				require.Equal(t, tt.want, *effort, source)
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
