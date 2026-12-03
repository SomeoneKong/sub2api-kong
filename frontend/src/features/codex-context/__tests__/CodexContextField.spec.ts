import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'

const { get } = vi.hoisted(() => ({ get: vi.fn() }))
vi.mock('@/api/client', () => ({ apiClient: { get } }))
vi.mock('vue-i18n', async () => ({
  ...(await vi.importActual<typeof import('vue-i18n')>('vue-i18n')),
  useI18n: () => ({ t: (key: string) => key })
}))

import CodexContextField from '../CodexContextField.vue'

describe('CodexContextField', () => {
  beforeEach(() => {
    get.mockReset()
  })

  it('新建 key 不读取，默认设置不提交，关掉开关才提交', async () => {
    const wrapper = mount(CodexContextField, { props: { keyId: null } })
    expect(get).not.toHaveBeenCalled()
    expect(wrapper.vm.payload()).toEqual({})
    await wrapper.get('[data-testid="codex-context-expand"]').trigger('click')
    expect(wrapper.vm.payload()).toEqual({ codex_context: { expand_context: false, models: [] } })
  })

  it('编辑 key 读出当前设置，没改动就不提交，改了才提交', async () => {
    get.mockResolvedValue({ data: { expand_context: false, models: [{ model: 'gpt-6.2-sol', compact_limit: 260000 }] } })
    const wrapper = mount(CodexContextField, { props: { keyId: 16 } })
    expect(wrapper.vm.payload()).toEqual({})
    await flushPromises()
    expect(get).toHaveBeenCalledWith('/keys/16/codex-context')
    expect(wrapper.vm.payload()).toEqual({})
    expect(wrapper.find('[data-testid="codex-context-row"]').exists()).toBe(false) // 默认收起
    await wrapper.get('[data-testid="codex-context-models-toggle"]').trigger('click')
    expect(wrapper.findAll('[data-testid="codex-context-row"]')).toHaveLength(1)

    await wrapper.get('[data-testid="codex-context-add"]').trigger('click')
    expect(wrapper.vm.payload()).toEqual({})
    await wrapper.findAll('[data-testid="codex-context-row"]')[1].findAll('input')[0].setValue('gpt-6.2-astra')
    expect(wrapper.vm.validate()).toBe('keys.codexContext.problem.empty')
    await wrapper.findAll('[data-testid="codex-context-row"]')[1].findAll('input')[2].setValue('244800')
    expect(wrapper.vm.validate()).toBe('')
    expect(wrapper.vm.payload()).toEqual({
      codex_context: {
        expand_context: false,
        models: [
          { model: 'gpt-6.2-sol', compact_limit: 260000 },
          { model: 'gpt-6.2-astra', compact_limit: 244800 }
        ]
      }
    })
  })

  it('没写完的数字收起后保存仍会拦下，不当成清空', async () => {
    get.mockResolvedValue({ data: { expand_context: true, models: [{ model: 'a', context_window: 9, compact_limit: 8 }] } })
    const wrapper = mount(CodexContextField, { props: { keyId: 16 } })
    await flushPromises()
    const toggle = wrapper.get('[data-testid="codex-context-models-toggle"]')
    await toggle.trigger('click')
    await wrapper.findAll('[data-testid="codex-context-row"] input')[1].setValue('-')
    await toggle.trigger('click')
    expect(wrapper.vm.validate()).toBe('keys.codexContext.problem.number')
  })

  it('读取失败时提示，保存不带这项设置', async () => {
    get.mockRejectedValue(new Error('boom'))
    const wrapper = mount(CodexContextField, { props: { keyId: 16 } })
    await flushPromises()
    expect(wrapper.find('[data-testid="codex-context-failed"]').exists()).toBe(true)
    expect(wrapper.vm.payload()).toEqual({})
    expect(wrapper.vm.validate()).toBe('')
  })
})
