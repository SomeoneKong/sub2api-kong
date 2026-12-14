/**
 * OpenAI OAuth 账号接不接 persistent（GPT-6.3 持久推理）请求的开关。
 *
 * 存在账号 extra 的 kong_persistent_enabled：只有明确写成 false 才不接，没有这个键时照常接。
 */
import { isOpenAIOAuthAccount } from '@/features/openai-session-limit/sessionLimit'

const EXTRA_KEY = 'kong_persistent_enabled'

interface AccountLike {
  platform?: string | null
  type?: string | null
  extra?: Record<string, unknown> | null
}

export function acceptsPersistent(account: AccountLike | null | undefined): boolean {
  return account?.extra?.[EXTRA_KEY] !== false
}

/**
 * 保存时调用：开关有改动才合并进 updatePayload.extra，避免用弹窗打开时的 extra 快照覆盖运行中写入的键。
 * extra 以 updatePayload 里已经组装好的为底，没有时用账号当前的。
 */
export function applyPersistentSwitch(
  updatePayload: Record<string, unknown>,
  account: AccountLike | null | undefined,
  accepts: boolean
): void {
  if (!account || !isOpenAIOAuthAccount(account) || accepts === acceptsPersistent(account)) {
    return
  }
  const base = (updatePayload.extra as Record<string, unknown> | undefined) ?? account.extra ?? {}
  const extra: Record<string, unknown> = { ...base }
  if (accepts) {
    delete extra[EXTRA_KEY]
  } else {
    extra[EXTRA_KEY] = false
  }
  updatePayload.extra = extra
}
