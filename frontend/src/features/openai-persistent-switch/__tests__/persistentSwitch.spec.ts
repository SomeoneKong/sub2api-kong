import { describe, expect, it } from 'vitest'
import { acceptsPersistent, applyPersistentSwitch } from '../persistentSwitch'

const oauth = (extra?: Record<string, unknown>) => ({ platform: 'openai', type: 'oauth', extra })

describe('acceptsPersistent', () => {
  it('只有明确关掉才不接', () => {
    expect(acceptsPersistent(oauth())).toBe(true)
    expect(acceptsPersistent(oauth({ kong_persistent_enabled: true }))).toBe(true)
    expect(acceptsPersistent(oauth({ kong_persistent_enabled: false }))).toBe(false)
    expect(acceptsPersistent(null)).toBe(true)
  })
})

describe('applyPersistentSwitch', () => {
  it('关掉时写 false，保留其他键', () => {
    const payload: Record<string, unknown> = {}
    applyPersistentSwitch(payload, oauth({ max_sessions: 3 }), false)
    expect(payload.extra).toEqual({ max_sessions: 3, kong_persistent_enabled: false })
  })

  it('重新打开时删除这个键', () => {
    const payload: Record<string, unknown> = {}
    applyPersistentSwitch(payload, oauth({ max_sessions: 3, kong_persistent_enabled: false }), true)
    expect(payload.extra).toEqual({ max_sessions: 3 })
  })

  it('没有改动时不碰 extra', () => {
    const payload: Record<string, unknown> = {}
    applyPersistentSwitch(payload, oauth(), true)
    applyPersistentSwitch(payload, oauth({ kong_persistent_enabled: false }), false)
    expect(payload).not.toHaveProperty('extra')
  })

  it('以已组装的 extra 为底', () => {
    const payload: Record<string, unknown> = { extra: { max_sessions: 5 } }
    applyPersistentSwitch(payload, oauth({ max_sessions: 3 }), false)
    expect(payload.extra).toEqual({ max_sessions: 5, kong_persistent_enabled: false })
  })

  it('非 OpenAI OAuth 账号不处理', () => {
    const payload: Record<string, unknown> = {}
    applyPersistentSwitch(payload, { platform: 'openai', type: 'apikey', extra: {} }, false)
    expect(payload).not.toHaveProperty('extra')
  })
})
