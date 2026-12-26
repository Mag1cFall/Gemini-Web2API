import { api, ApiError, appURL } from '@/lib/api'

export type LoginTarget = 'enterprise' | 'personal'
export type BrowserLoginMode = 'window' | 'remote'
export interface BrowserLoginSession {
  id: string
  mode: BrowserLoginMode
  target: LoginTarget
  expires_at: string
  account_id?: string
  email?: string
}
export interface BrowserLoginStatus extends BrowserLoginSession {
  state: 'waiting' | 'closed' | 'checking'
}
export interface BrowserLoginAvailability {
  active?: BrowserLoginStatus
  available: boolean
  mode: BrowserLoginMode
  reason?: string
}

export type BrowserLoginSessionOwner = 'match' | 'other_account' | 'new_account'

// browserLoginKey 是当前浏览器登录可用性与活动会话的查询键
export const browserLoginKey = ['browser-login'] as const

// sessionOwner 判断服务端活动登录窗口是否属于当前页面上下文，避免跨账号误展示会话
export function sessionOwner(
  session: BrowserLoginSession | undefined,
  accountId?: string,
): BrowserLoginSessionOwner | undefined {
  if (!session) return undefined
  if (accountId) {
    if (session.account_id === accountId) return 'match'
    return session.account_id ? 'other_account' : 'new_account'
  }
  return session.account_id ? 'other_account' : 'match'
}

const path = '/api/browser-login'
const sessionPath = (id: string) => path + '/' + encodeURIComponent(id)

export const browserLogin = {
  availability: () => api<BrowserLoginAvailability>(path),
  start: (target: LoginTarget) =>
    api<BrowserLoginStatus>(path, { method: 'POST', json: { target } }),
  relogin: (accountId: string) =>
    api<BrowserLoginStatus>(path, { method: 'POST', json: { account_id: accountId } }),
  status: (id: string, signal: AbortSignal) => api<BrowserLoginStatus>(sessionPath(id), { signal }),
  cancel: (id: string) => api<undefined>(sessionPath(id), { method: 'DELETE' }),
  finish: (id: string) =>
    api<{ account_id: string; email: string }>(sessionPath(id) + '/finish', {
      method: 'POST',
      json: {},
    }),
  viewURL(id: string) {
    const url = new URL(window.location.origin)
    url.pathname = appURL(sessionPath(id) + '/view')
    url.protocol = url.protocol === 'https:' ? 'wss:' : 'ws:'
    return url.href
  },
  expired(error: unknown) {
    return error instanceof ApiError && (error.status === 404 || error.status === 410)
  },
}
