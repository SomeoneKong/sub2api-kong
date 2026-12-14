package service

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOpenAIStreamFailureDetail(t *testing.T) {
	t.Run("response.failed keeps the cause and drops conversation content", func(t *testing.T) {
		payload := `{"type":"response.failed","sequence_number":9,"response":{"id":"resp_1","status":"failed","instructions":"SECRET ` + strings.Repeat("x", 4096) +
			`","output":[{"type":"message","content":"SECRET"}],"tools":[{"name":"SECRET"}],"metadata":{"k":"SECRET"},"error":{"code":"server_error","message":"a < b & c","param":null,` +
			`"misalignment":{"detailed_explanation":"SECRET","steer":{"message":"SECRET"}}},"incomplete_details":{"reason":"content_filter","x":"SECRET"}}}`
		require.Equal(t, `{"type":"response.failed","sequence_number":9,"response":{"id":"resp_1","status":"failed","error":{"code":"server_error","message":"a < b & c"},"incomplete_details":{"reason":"content_filter"}}}`,
			openAIStreamFailureDetail([]byte(payload)))
	})
	t.Run("an empty output shows that nothing was produced", func(t *testing.T) {
		payload := `{"type":"response.failed","response":{"status":"failed","output":[],"error":null}}`
		require.Equal(t, `{"type":"response.failed","response":{"status":"failed","output":[]}}`, openAIStreamFailureDetail([]byte(payload)))
	})
	t.Run("bare error frames stay intact", func(t *testing.T) {
		for _, payload := range []string{
			`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded","status":529}}`,
			`{"type":"error","code":"rate_limit_exceeded","message":"slow down","param":"x"}`,
			`{"error":{"message":"chat completions"}}`,
			`{"detail":"Unauthorized"}`,
			`{"error":"plain text"}`,
			`{"type":"error","error":{"type":"usage_limit_reached","message":"limit","plan_type":"pro","resets_at":1797235177,"resets_in_seconds":60}}`,
		} {
			require.JSONEq(t, payload, openAIStreamFailureDetail([]byte(payload)))
		}
	})
	t.Run("retry hints survive, other headers do not", func(t *testing.T) {
		payload := `{"type":"error","error":{"code":"server_is_overloaded","retry_after":3,"headers":{"retry-after":"3","x-private":"SECRET"}}}`
		require.Equal(t, `{"type":"error","error":{"code":"server_is_overloaded","retry_after":3,"headers":{"retry-after":"3"}}}`, openAIStreamFailureDetail([]byte(payload)))
	})
	t.Run("plain text is kept", func(t *testing.T) {
		for _, payload := range []string{"upstream closed", "null", ""} {
			require.Equal(t, payload, openAIStreamFailureDetail([]byte(payload)))
		}
	})
	t.Run("nothing is returned when the cause cannot be told from content", func(t *testing.T) {
		for _, payload := range []string{`{"type":"response.failed","response":{"instructions":"SECRET`, `["SECRET"]`, `{"unknown":"SECRET"}`, `{"response":{"output":[{"a":1}]}}`} {
			require.Empty(t, openAIStreamFailureDetail([]byte(payload)))
		}
	})
}

func TestRecordOpenAIStreamUpstreamError_DetailHasNoConversation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{LogUpstreamErrorBody: true, LogUpstreamErrorBodyMaxBytes: 2048}}}
	payload := `{"type":"response.failed","response":{"id":"resp_1","instructions":"SECRET ` + strings.Repeat("x", 4096) + `","error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded."}}}`
	svc.recordOpenAIStreamUpstreamError(c, &Account{ID: 7, Platform: PlatformOpenAI}, true, "rid", openAIStreamFailedAfterOutputKind, []byte(payload), "Our servers are currently overloaded.")

	v, _ := c.Get(OpsUpstreamErrorsKey)
	events, _ := v.([]*OpsUpstreamErrorEvent)
	require.Len(t, events, 1)
	topLevel := c.GetString(OpsUpstreamErrorDetailKey)
	for _, detail := range []string{events[0].Detail, topLevel} {
		require.NotContains(t, detail, "SECRET")
		require.Contains(t, detail, "server_is_overloaded")
	}
}
