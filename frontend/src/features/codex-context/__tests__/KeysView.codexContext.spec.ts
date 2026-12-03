import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'

import type { ApiKey } from '@/types'

const { create, update, list, get, showError, showSuccess, showWarning, getAvailable } = vi.hoisted(() => ({
  create: vi.fn(),
  update: vi.fn(),
  list: vi.fn(),
  get: vi.fn(),
  showError: vi.fn(),
  showSuccess: vi.fn(),
  showWarning: vi.fn(),
  getAvailable: vi.fn()
}))

vi.mock('@/api/client', () => ({ apiClient: { get } }))
vi.mock('@/api', () => ({
  keysAPI: { list, create, update, delete: vi.fn(), toggleStatus: vi.fn() },
  authAPI: { getPublicSettings: vi.fn().mockResolvedValue({}) },
  usageAPI: { getDashboardApiKeysUsage: vi.fn().mockResolvedValue({ stats: {} }) },
  userGroupsAPI: { getAvailable, getUserGroupRates: vi.fn().mockResolvedValue({}) }
}))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showError, showSuccess, showWarning }) }))
vi.mock('@/stores/onboarding', () => ({ useOnboardingStore: () => ({ isCurrentStep: () => false, nextStep: vi.fn() }) }))
vi.mock('@/composables/useClipboard', () => ({ useClipboard: () => ({ copyToClipboard: vi.fn() }) }))
vi.mock('vue-i18n', async () => ({
  ...(await vi.importActual<typeof import('vue-i18n')>('vue-i18n')),
  useI18n: () => ({ t: (key: string) => key })
}))

import KeysView from '@/views/user/KeysView.vue'

const key = {
  id: 16, user_id: 1, key: 'sk-x', name: 'macmini', group_id: 1, status: 'active', ip_whitelist: [], ip_blacklist: [],
  quota: 0, quota_used: 0, expires_at: null, created_at: '', updated_at: '', rate_limit_5h: 0, rate_limit_1d: 0, rate_limit_7d: 0
} as unknown as ApiKey

const passthrough = { template: '<div><slot /><slot name="actions" /><slot name="table" /><slot name="footer" /></div>' }

async function mountView(): Promise<VueWrapper> {
  const wrapper = mount(KeysView, {
    global: {
      stubs: {
        AppLayout: passthrough,
        TablePageLayout: passthrough,
        DataTable: { name: 'DataTable', props: ['data'], template: '<div><div v-for="row in data" :key="row.id"><slot name="cell-actions" :row="row" /></div></div>' },
        BaseDialog: { props: ['show'], template: '<div v-if="show"><slot /><slot name="footer" /></div>' },
        Select: { name: 'Select', props: ['modelValue', 'options'], emits: ['update:modelValue'], template: '<div />' },
        Pagination: true, ConfirmDialog: true, EmptyState: true, SearchInput: true, Icon: true, UseKeyModal: true,
        BulkEditKeysModal: true, EndpointPopover: true, GroupBadge: true, GroupOptionItem: true, Teleport: true
      }
    }
  })
  await flushPromises()
  return wrapper
}

const editButton = (wrapper: VueWrapper) => wrapper.findAll('button').find((b) => b.text().includes('common.edit'))!

describe('key 弹窗里的 Codex 上下文设置', () => {
  beforeEach(() => {
    for (const fn of [create, update, list, get, showError, showSuccess, showWarning, getAvailable]) fn.mockReset()
    list.mockResolvedValue({ items: [key], total: 1, page: 1, page_size: 20, pages: 1 })
    getAvailable.mockResolvedValue([{ id: 1, name: 'g', platform: 'openai', rate_multiplier: 1, subscription_type: 'standard' }])
    get.mockResolvedValue({ data: { expand_context: true, models: [] } })
  })

  it('编辑：没改不带，关掉开关后随保存请求提交', async () => {
    update.mockResolvedValue(key)
    const wrapper = await mountView()
    await editButton(wrapper).trigger('click')
    await flushPromises()
    await wrapper.get('#key-form').trigger('submit')
    await flushPromises()
    expect(update).toHaveBeenCalledTimes(1)
    expect(update.mock.calls[0][1]).not.toHaveProperty('codex_context')

    await editButton(wrapper).trigger('click')
    await flushPromises()
    await wrapper.get('[data-testid="codex-context-expand"]').trigger('click')
    await wrapper.get('#key-form').trigger('submit')
    await flushPromises()
    expect(update.mock.calls[1][1]).toMatchObject({ name: 'macmini', codex_context: { expand_context: false, models: [] } })
    wrapper.unmount()
  })

  it('编辑：后端说明这项没保存时，把它的说明显示出来', async () => {
    update.mockRejectedValue({ reason: 'CODEX_CONTEXT_SAVE_FAILED', message: '请再保存一次' })
    const wrapper = await mountView()
    await editButton(wrapper).trigger('click')
    await flushPromises()
    await wrapper.get('[data-testid="codex-context-expand"]').trigger('click')
    await wrapper.get('#key-form').trigger('submit')
    await flushPromises()
    expect(showError).toHaveBeenCalledWith('keys.codexContext.updatedNotSaved')
    expect(wrapper.find('#key-form').exists()).toBe(true)
    wrapper.unmount()
  })

  it('弹窗开着时换到另一把 key，旧 key 的设置不会带过去', async () => {
    const other = { ...key, id: 17, name: 'other' }
    list.mockResolvedValue({ items: [key, other], total: 2, page: 1, page_size: 20, pages: 1 })
    get.mockImplementation((url: string) => Promise.resolve({ data: { expand_context: !url.includes('/16/'), models: [] } }))
    update.mockResolvedValue(other)
    const wrapper = await mountView()
    const edits = wrapper.findAll('button').filter((b) => b.text().includes('common.edit'))
    await edits[0].trigger('click')
    await flushPromises()
    await edits[1].trigger('click')
    await flushPromises()
    await wrapper.get('[data-testid="codex-context-expand"]').trigger('click')
    await wrapper.get('#key-form').trigger('submit')
    await flushPromises()
    expect(update.mock.calls[0][0]).toBe(17)
    expect(update.mock.calls[0][1].codex_context).toEqual({ expand_context: false, models: [] })
    wrapper.unmount()
  })

  it('新建：带上设置；key 建好但设置没存成时提示', async () => {
    create.mockResolvedValue({ ...key, codex_context_not_saved: true })
    const wrapper = await mountView()
    await wrapper.get('[data-tour="keys-create-btn"]').trigger('click')
    await flushPromises()
    await wrapper.get('[data-tour="key-form-name"]').setValue('new')
    wrapper.findComponent('[data-tour="key-form-group"]').vm.$emit('update:modelValue', 1)
    await wrapper.get('[data-testid="codex-context-expand"]').trigger('click')
    await wrapper.get('#key-form').trigger('submit')
    await flushPromises()
    expect(create.mock.calls[0].at(-1)).toEqual({ codex_context: { expand_context: false, models: [] } })
    expect(showSuccess).toHaveBeenCalled()
    expect(showWarning).toHaveBeenCalledWith('keys.codexContext.createdNotSaved')
    expect(get).not.toHaveBeenCalled()
    wrapper.unmount()
  })
})
