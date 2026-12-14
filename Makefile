.PHONY: build build-backend build-frontend test test-backend test-frontend test-frontend-critical

FRONTEND_CRITICAL_VITEST := \
	src/i18n/__tests__/localeKeyCompleteness.spec.ts \
	src/api/__tests__/client.spec.ts \
	src/api/__tests__/tokenRefresh.spec.ts \
	src/api/__tests__/keys.bulkUpdate.spec.ts \
	src/composables/__tests__/useModelWhitelist.spec.ts \
	src/components/account/__tests__/OpenAIReferralCell.spec.ts \
	src/components/account/__tests__/OpenAIReferralCell.transport.spec.ts \
	src/components/account/__tests__/OpenAIQuotaResetCell.spark_shadow.spec.ts \
	src/constants/__tests__/platforms.spec.ts \
	src/components/account/__tests__/credentialsBuilder.platformCatalog.spec.ts \
	src/components/account/__tests__/CNProviderQuotaCell.spec.ts \
	src/components/account/__tests__/CreateAccountModal.spec.ts \
	src/components/account/__tests__/EditAccountModal.spec.ts \
	src/components/account/__tests__/credentialsBuilder.spec.ts \
	src/components/account/__tests__/OpenCodeGoProtocolRulesEditor.spec.ts \
	src/components/keys/__tests__/BulkEditKeysModal.spec.ts \
	src/components/admin/user/__tests__/UserPlatformQuotaModal.spec.ts \
	src/views/user/__tests__/KeysView.spec.ts \
	src/api/__tests__/channelMonitorV2.spec.ts \
	src/views/auth/__tests__/LinuxDoCallbackView.spec.ts \
	src/views/auth/__tests__/WechatCallbackView.spec.ts \
	src/views/user/__tests__/PaymentView.spec.ts \
	src/views/user/__tests__/PaymentResultView.spec.ts \
	src/views/user/__tests__/ChannelStatusView.mode.spec.ts \
	src/components/user/profile/__tests__/ProfileInfoCard.spec.ts \
	src/components/user/profile/__tests__/ProfileIdentityBindingsSection.spec.ts \
	src/views/admin/__tests__/SettingsView.spec.ts \
	src/features/channel-monitor-v2/__tests__/designSystem.structure.spec.ts \
	src/features/channel-monitor-v2/__tests__/monitorFormat.spec.ts \
	src/features/channel-monitor-v2/__tests__/monitorZoom.spec.ts \
	src/components/admin/channel/__tests__/PricingEntryCard.modelDefaultPrice.spec.ts \
	src/features/request-features/__tests__/requestFeatures.spec.ts \
	src/features/openai-fingerprint-test/__tests__/api.spec.ts \
	src/features/openai-fingerprint-test/__tests__/labels.spec.ts \
	src/features/openai-fingerprint-test/__tests__/FingerprintTestMenuItem.spec.ts \
	src/features/openai-fingerprint-test/__tests__/FingerprintTestHost.spec.ts \
	src/features/openai-downgrade-guard/__tests__/guardHold.spec.ts \
	src/features/openai-usage-window/__tests__/fiveHourWindow.spec.ts \
	src/features/usage-latency/__tests__/outputSpeed.spec.ts \
	src/features/openai-persistent-switch/__tests__/persistentSwitch.spec.ts \
	src/features/openai-persistent-switch/__tests__/EditAccountModal.persistentSwitch.spec.ts \
	src/features/openai-session-limit/__tests__/sessionLimit.spec.ts \
	src/features/openai-session-limit/__tests__/EditAccountModal.sessionLimit.spec.ts \
	src/features/openai-session-limit/__tests__/AccountCapacityCell.sessionLimit.spec.ts \
	src/features/api-key-distribution/__tests__/ApiKeyDistributionChart.spec.ts \
	src/features/codex-context/__tests__/codexContext.spec.ts \
	src/features/codex-context/__tests__/CodexContextField.spec.ts \
	src/features/codex-context/__tests__/KeysView.codexContext.spec.ts \
	src/features/api-key-projects/__tests__/aggregate.spec.ts \
	src/features/api-key-projects/__tests__/ApiKeyProjectsView.spec.ts

# 一键编译前后端
build: build-backend build-frontend

# 编译后端（复用 backend/Makefile）
build-backend:
	@$(MAKE) -C backend build

# 编译前端（需要已安装依赖）
build-frontend:
	@pnpm --dir frontend run build

# 运行测试（后端 + 前端）
test: test-backend test-frontend

test-backend:
	@$(MAKE) -C backend test

test-frontend:
	@pnpm --dir frontend run lint:check
	@pnpm --dir frontend run typecheck
	@$(MAKE) test-frontend-critical

test-frontend-critical:
	@pnpm --dir frontend exec vitest run $(FRONTEND_CRITICAL_VITEST)
