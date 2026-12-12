package handler

import (
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestBindRequestedReasoningEffortRecordsCodexUltra(t *testing.T) {
	tests := []struct {
		name     string
		metadata string
		effort   string
		want     string
	}{
		{"ultra sent as xhigh", `{"model":"gpt-6.3-astra","reasoning_effort":"ultra"}`, "xhigh", "ultra"},
		{"ultra sent as max", `{"model":"gpt-6-sol","reasoning_effort":"ultra"}`, "max", "ultra"},
		{"other modes come from the body", `{"reasoning_effort":"max"}`, "low", "low"},
		{"persistent", `{"reasoning_effort":"persistent"}`, "disabled", "persistent"},
		{"no metadata", "", "high", "high"},
		{"malformed metadata", `{"reasoning_effort":`, "high", "high"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bind := map[string]func(*gin.Context, []byte){
				"body": func(c *gin.Context, body []byte) { bindRequestedReasoningEffort(c, body, "gpt-6.3-astra") },
				"fields": func(c *gin.Context, body []byte) {
					bindRequestedReasoningEffortWithFields(c, body, "gpt-6.3-astra", tt.effort, "", "", false)
				},
			}
			for source, run := range bind {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
				if tt.metadata != "" {
					c.Request.Header.Set("X-Codex-Turn-Metadata", tt.metadata)
				}
				run(c, []byte(`{"model":"gpt-6.3-astra","input":[],"reasoning":{"effort":"`+tt.effort+`"}}`))
				got := service.RequestedReasoningEffortFromContext(c.Request.Context())
				require.NotNil(t, got, source)
				require.Equal(t, tt.want, *got, source)
			}
		})
	}
}
