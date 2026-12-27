package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestKongUpstreamSafetyRefusalBanDefaultOff(t *testing.T) {
	cases := []struct {
		name      string
		rawConfig string
	}{
		{name: "empty_config", rawConfig: ""},
		{name: "legacy_json_without_field", rawConfig: `{"enabled":false,"mode":"off","all_groups":true,"auto_ban_enabled":true,"ban_threshold":1,"violation_window_hours":24}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]string{
				SettingKeyRiskControlEnabled: "true",
			}
			if tc.rawConfig != "" {
				values[SettingKeyContentModerationConfig] = tc.rawConfig
			}
			repo := &banCountArgsTestRepo{}
			userRepo := &contentModerationTestUserRepo{user: &User{ID: 601, Role: RoleUser, Status: StatusActive}}
			svc := NewContentModerationService(
				&contentModerationTestSettingRepo{values: values},
				repo, nil, nil, userRepo, nil, nil, nil,
			)
			t.Cleanup(svc.Stop)

			view, err := svc.GetConfig(context.Background())
			require.NoError(t, err)
			require.True(t, view.CyberPolicyExcludeFromBanCount)

			svc.RecordOpenAISafetyEvent(context.Background(), OpenAISafetyRecordInput{
				RequestID:       "req-openai-safety",
				UserID:          601,
				UserEmail:       "user601@example.com",
				Endpoint:        "/v1/responses",
				Provider:        PlatformOpenAI,
				Model:           "gpt-6.3-astra",
				Prompt:          "risky prompt",
				Category:        "openai_safety:invalid_prompt",
				UpstreamStatus:  http.StatusBadRequest,
				UpstreamCode:    "invalid_prompt",
				UpstreamMessage: "Invalid prompt: violating our usage policy.",
			})

			svc.RecordCyberPolicyEvent(context.Background(), CyberPolicyRecordInput{
				RequestID:       "req-cyber",
				UserID:          601,
				UserEmail:       "user601@example.com",
				Endpoint:        "/v1/responses",
				Provider:        PlatformOpenAI,
				Model:           "gpt-6.3-astra",
				Prompt:          "cyber prompt",
				UpstreamStatus:  http.StatusBadRequest,
				UpstreamMessage: "flagged",
			})

			require.Empty(t, repo.snapshotCountCalls(), "默认不把上游安全拒绝计入自动封号")
			require.Equal(t, StatusActive, userRepo.user.Status)
			logs := repo.snapshotLogs()
			require.Len(t, logs, 2)
			for _, log := range logs {
				require.True(t, log.Flagged)
				require.Zero(t, log.ViolationCount)
				require.False(t, log.AutoBanned)
			}
		})
	}
}
