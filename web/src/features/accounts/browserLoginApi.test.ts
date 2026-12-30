import { afterEach, describe, expect, it, vi } from 'vitest'

import {
  browserLogin,
  type BrowserLoginSession,
  sessionOwner,
} from '@/features/accounts/browserLoginApi'
import { api, ApiError } from '@/lib/api'

vi.mock('@/lib/api', () => ({
  api: vi.fn(),
  appURL: (path: string) => '/admin' + path,
  ApiError: class extends Error {
    constructor(readonly status: number) {
      super()
    }
  },
}))

afterEach(() => {
  vi.clearAllMocks()
  vi.unstubAllGlobals()
})

describe('browser login', () => {
  it.each(['personal', 'enterprise'] as const)('starts %s with only the target', async (target) => {
    await browserLogin.start(target)
    expect(api).toHaveBeenCalledWith('/api/browser-login', { method: 'POST', json: { target } })
  })
  it('starts account re-login with only account_id', async () => {
    await browserLogin.relogin('browser-0123456789abcdef0123456789abcdef')
    expect(api).toHaveBeenCalledWith('/api/browser-login', {
      method: 'POST',
      json: { account_id: 'browser-0123456789abcdef0123456789abcdef' },
    })
  })
  it('reads availability from /api/browser-login', async () => {
    await browserLogin.availability()
    expect(api).toHaveBeenCalledWith('/api/browser-login')
  })
  it('matches active session ownership across add-new and account re-login contexts', () => {
    const base: BrowserLoginSession = {
      id: 'sess-1',
      mode: 'remote',
      target: 'enterprise',
      expires_at: '2026-12-27T00:00:00Z',
    }
    const reloginSession: BrowserLoginSession = {
      ...base,
      account_id: 'acc-1',
      email: 'alice@example.com',
    }
    expect(sessionOwner(undefined)).toBeUndefined()
    expect(sessionOwner(undefined, 'acc-1')).toBeUndefined()
    expect(sessionOwner(base)).toBe('match')
    expect(sessionOwner(reloginSession)).toBe('other_account')
    expect(sessionOwner(reloginSession, 'acc-1')).toBe('match')
    expect(sessionOwner(reloginSession, 'acc-2')).toBe('other_account')
    expect(sessionOwner(base, 'acc-1')).toBe('new_account')
  })
  it('scopes polling, confirmation and cancellation to one session', async () => {
    const { signal } = new AbortController()
    await browserLogin.status('a/b', signal)
    await browserLogin.finish('a/b')
    await browserLogin.cancel('a/b')
    expect(vi.mocked(api).mock.calls).toEqual([
      ['/api/browser-login/a%2Fb', { signal }],
      ['/api/browser-login/a%2Fb/finish', { method: 'POST', json: {} }],
      ['/api/browser-login/a%2Fb', { method: 'DELETE' }],
    ])
  })
  it.each([
    ['http', 'ws'],
    ['https', 'wss'],
  ])('uses the %s origin and service prefix', (http, ws) => {
    vi.stubGlobal('window', { location: { origin: http + '://host.test:9090' } })
    expect(browserLogin.viewURL('a/b?c')).toBe(
      ws + '://host.test:9090/admin/api/browser-login/a%2Fb%3Fc/view',
    )
  })
  it('keeps retryable failures active', () => {
    for (const status of [0, 400, 403, 404, 409, 410, 500]) {
      expect(browserLogin.expired(new ApiError(status, 'test', 'test'))).toBe(
        status === 404 || status === 410,
      )
    }
  })
})
