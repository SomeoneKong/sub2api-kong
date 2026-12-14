import { beforeEach, describe, expect, it, vi } from 'vitest'
import { defineComponent } from 'vue'
import { mount } from '@vue/test-utils'

const { updateAccountMock, checkMixedChannelRiskMock } = vi.hoisted(() => ({
  updateAccountMock: vi.fn(),
  checkMixedChannelRiskMock: vi.fn()
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({ showError: vi.fn(), showSuccess: vi.fn(), showInfo: vi.fn() })
}))

vi.mock('@/stores/auth', () => ({
  useAuthStore: () => ({ isSimpleMode: true })
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    accounts: { update: updateAccountMock, checkMixedChannelRisk: checkMixedChannelRiskMock },
    settings: {
      getWebSearchEmulationConfig: vi.fn().mockResolvedValue({ enabled: false, providers: [] }),
      getSettings: vi.fn().mockResolvedValue({})
    },
    tlsFingerprintProfiles: { list: vi.fn().mockResolvedValue([]) }
  }
}))

vi.mock('@/api/admin/accounts', () => ({
  getAntigravityDefaultModelMapping: vi.fn()
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return { ...actual, useI18n: () => ({ t: (key: string) => key }) }
})

import EditAccountModal from '@/components/account/EditAccountModal.vue'

const BaseDialogStub = defineComponent({
  name: 'BaseDialog',
  props: { show: { type: Boolean, default: false } },
  template: '<div v-if="show"><slot /><slot name="footer" /></div>'
})

function buildOpenAIAccount(type: string, extra: Record<string, unknown>) {
  return {
    id: 7,
    name: 'OpenAI',
    notes: '',
    platform: 'openai',
    type,
    credentials: type === 'oauth' ? { access_token: 'oauth-token' } : { api_key: 'sk-test', base_url: 'https://api.openai.com' },
    extra,
    max_sessions: typeof extra.max_sessions === 'number' ? extra.max_sessions : undefined,
    proxy_id: null,
    concurrency: 8,
    priority: 1,
    rate_multiplier: 1,
    status: 'active',
    group_ids: [],
    expires_at: null,
    auto_pause_on_expired: false
  } as any
}

function mountModal(account: any) {
  return mount(EditAccountModal, {
    props: { show: true, account, proxies: [], groups: [] },
    global: {
      stubs: { BaseDialog: BaseDialogStub, Icon: true, ProxySelector: true, GroupSelector: true, ModelWhitelistSelector: true }
    }
  })
}

async function submit(wrapper: ReturnType<typeof mountModal>) {
  await wrapper.get('form#edit-account-form').trigger('submit.prevent')
  expect(updateAccountMock).toHaveBeenCalledTimes(1)
  return updateAccountMock.mock.calls[0]?.[1]
}

describe('EditAccountModal 的 persistent 开关', () => {
  beforeEach(() => {
    updateAccountMock.mockReset().mockImplementation(async (_id: number, payload: any) => payload)
    checkMixedChannelRiskMock.mockReset().mockResolvedValue({ has_risk: false })
  })

  it('没设置的账号显示为接，关掉后写回 false', async () => {
    const wrapper = mountModal(buildOpenAIAccount('oauth', { max_sessions: 3 }))
    const toggle = wrapper.get('[data-testid="openai-persistent-switch"]')
    expect(toggle.attributes('aria-checked')).toBe('true')
    await toggle.trigger('click')
    const payload = await submit(wrapper)
    expect(payload.extra).toMatchObject({ max_sessions: 3, kong_persistent_enabled: false })
    wrapper.unmount()
  })

  it('重新打开即删掉设置，同时改会话数上限互不覆盖', async () => {
    const wrapper = mountModal(buildOpenAIAccount('oauth', { max_sessions: 3, kong_persistent_enabled: false }))
    const toggle = wrapper.get('[data-testid="openai-persistent-switch"]')
    expect(toggle.attributes('aria-checked')).toBe('false')
    await toggle.trigger('click')
    await wrapper.get('[data-testid="openai-max-sessions"]').setValue('5')
    const payload = await submit(wrapper)
    expect(payload.extra.max_sessions).toBe(5)
    expect(payload.extra).not.toHaveProperty('kong_persistent_enabled')
    wrapper.unmount()
  })

  it('关着的账号只改别的设置时，开关保持关闭', async () => {
    const wrapper = mountModal(buildOpenAIAccount('oauth', { max_sessions: 3, kong_persistent_enabled: false }))
    await wrapper.get('[data-testid="openai-max-sessions"]').setValue('5')
    const payload = await submit(wrapper)
    expect(payload.extra).toMatchObject({ max_sessions: 5, kong_persistent_enabled: false })
    wrapper.unmount()
  })

  it('API Key 账号不显示', () => {
    const wrapper = mountModal(buildOpenAIAccount('apikey', {}))
    expect(wrapper.find('[data-testid="openai-persistent-switch"]').exists()).toBe(false)
    wrapper.unmount()
  })
})
