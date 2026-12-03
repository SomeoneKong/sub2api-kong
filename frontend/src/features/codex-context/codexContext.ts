/**
 * API key 的 Codex 客户端上下文设置（设计见 DESIGN-codex-compact-limit.md）。
 *
 * 三层：官方窗口 → 是否扩大到最大（默认开）→ 按模型单独设置（可选）。设置随新建、更新 key 的请求一起提交，
 * 请求里不带 codex_context 就不改。
 */
import { apiClient } from '@/api/client'
import type { CodexContextSettings } from '@/types'

/**
 * 界面里的一行。数值按原文保留（输入框用文本框，原生数字框在没写完时给的是空串，会被当成清空），提交前再校验、转换。
 */
export interface CodexContextRow {
  model: string
  contextWindow: number | string | null
  compactLimit: number | string | null
}

export interface CodexContextForm {
  expand: boolean
  rows: CodexContextRow[]
}

export type CodexContextProblem = 'model' | 'duplicate' | 'empty' | 'number'

export function defaultCodexContext(): CodexContextSettings {
  return { expand_context: true, models: [] }
}

export async function getCodexContext(keyId: number): Promise<CodexContextSettings> {
  const { data } = await apiClient.get<CodexContextSettings>(`/keys/${keyId}/codex-context`)
  return { expand_context: data.expand_context, models: data.models ?? [] }
}

export function toForm(settings: CodexContextSettings): CodexContextForm {
  return {
    expand: settings.expand_context,
    rows: settings.models.map((m) => ({
      model: m.model,
      contextWindow: m.context_window ?? null,
      compactLimit: m.compact_limit ?? null
    }))
  }
}

/** 完全空白的行当作没填，不提交。 */
function filledRows(form: CodexContextForm): CodexContextRow[] {
  return form.rows.filter((row) => row.model.trim() !== '' || !isBlank(row.contextWindow) || !isBlank(row.compactLimit))
}

function isBlank(value: number | string | null): boolean {
  return value === null || String(value).trim() === ''
}

/** 空着为 undefined，不是纯数字为 NaN。 */
function toTokens(value: number | string | null): number | undefined {
  if (isBlank(value)) return undefined
  const text = String(value).trim()
  return /^\d+$/.test(text) ? Number(text) : NaN
}

/** 找出第一处填写问题；与后端的校验口径一致。 */
export function findProblem(form: CodexContextForm): { kind: CodexContextProblem; model: string } | null {
  const seen = new Set<string>()
  for (const row of filledRows(form)) {
    const model = row.model.trim()
    if (!model) return { kind: 'model', model }
    if (seen.has(model)) return { kind: 'duplicate', model }
    seen.add(model)
    if (isBlank(row.contextWindow) && isBlank(row.compactLimit)) return { kind: 'empty', model }
    for (const value of [toTokens(row.contextWindow), toTokens(row.compactLimit)]) {
      if (value !== undefined && (!Number.isInteger(value) || value <= 0 || value > 100_000_000)) {
        return { kind: 'number', model }
      }
    }
  }
  return null
}

export function toSettings(form: CodexContextForm): CodexContextSettings {
  return {
    expand_context: form.expand,
    models: filledRows(form).map((row) => {
      const contextWindow = toTokens(row.contextWindow)
      const compactLimit = toTokens(row.compactLimit)
      return {
        model: row.model.trim(),
        ...(contextWindow === undefined ? {} : { context_window: contextWindow }),
        ...(compactLimit === undefined ? {} : { compact_limit: compactLimit })
      }
    })
  }
}

/** 后端为这项设置给的错误对应的文案键；其他错误返回空串，由调用处用原来的文案。 */
export function codexContextErrorKey(error: unknown): string {
  const { reason } = (error ?? {}) as { reason?: string }
  switch (reason) {
    case 'CODEX_CONTEXT_SAVE_FAILED':
      return 'keys.codexContext.updatedNotSaved'
    case 'CODEX_CONTEXT_INVALID':
      return 'keys.codexContext.invalid'
    case 'CODEX_CONTEXT_UNAVAILABLE':
      return 'keys.codexContext.unavailable'
    default:
      return ''
  }
}
