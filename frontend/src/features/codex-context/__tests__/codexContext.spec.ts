import { describe, expect, it, vi } from 'vitest'

vi.mock('@/api/client', () => ({ apiClient: { get: vi.fn() } }))

import { codexContextErrorKey, defaultCodexContext, findProblem, toForm, toSettings } from '../codexContext'

const row = (model: string, contextWindow: number | string | null, compactLimit: number | string | null) => ({
  model,
  contextWindow,
  compactLimit
})

describe('Codex 上下文设置', () => {
  it('默认是扩大窗口、没有按模型设置，来回转换不变', () => {
    const settings = defaultCodexContext()
    expect(settings).toEqual({ expand_context: true, models: [] })
    expect(toSettings(toForm(settings))).toEqual(settings)
    const custom = {
      expand_context: false,
      models: [{ model: 'gpt-6.2-sol', compact_limit: 260000 }, { model: 'a', context_window: 5, compact_limit: 4 }]
    }
    expect(toSettings(toForm(custom))).toEqual(custom)
  })

  it('提交时去掉空白行，空着的数值不带', () => {
    expect(
      toSettings({ expand: true, rows: [row(' gpt-6.2-sol ', '', 260000), row('', null, ''), row('b', '300', null)] })
    ).toEqual({
      expand_context: true,
      models: [
        { model: 'gpt-6.2-sol', compact_limit: 260000 },
        { model: 'b', context_window: 300 }
      ]
    })
  })

  it.each([
    ['没填模型名', [row('', 100, null)], 'model'],
    ['重复', [row('a', 1, null), row('a ', null, 2)], 'duplicate'],
    ['两项都空', [row('a', null, '')], 'empty'],
    ['不是正整数', [row('a', 1.5, null)], 'number'],
    ['零', [row('a', null, 0)], 'number'],
    ['过大', [row('a', null, 100000001)], 'number'],
    ['没写完的负号', [row('a', '-', 5)], 'number'],
    ['科学计数', [row('a', '1e3', null)], 'number']
  ])('%s 时指出问题', (_name, rows, kind) => {
    expect(findProblem({ expand: true, rows })?.kind).toBe(kind)
  })

  it('空白行不算问题', () => {
    expect(findProblem({ expand: true, rows: [row('', null, '')] })).toBeNull()
  })

  it('只认这项设置自己的错误，给出文案键', () => {
    expect(codexContextErrorKey({ reason: 'CODEX_CONTEXT_SAVE_FAILED', message: 'x' })).toBe('keys.codexContext.updatedNotSaved')
    expect(codexContextErrorKey({ reason: 'CODEX_CONTEXT_INVALID' })).toBe('keys.codexContext.invalid')
    expect(codexContextErrorKey({ reason: 'OTHER', message: 'x' })).toBe('')
    expect(codexContextErrorKey(undefined)).toBe('')
  })
})
