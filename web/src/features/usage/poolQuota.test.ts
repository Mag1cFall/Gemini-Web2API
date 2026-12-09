import { describe, expect, test } from 'vitest'

import type { Account } from '@/features/accounts/types'
import {
  earliestAccountRecovery,
  effectiveModelCooldown,
  remainingRatio,
  remainingTone,
  summarizeWindow,
  usedRatioTone,
} from '@/features/usage/poolQuota'

const baseAccount: Account = {
  account_id: 'acc-1',
  state: 'cooldown',
  enabled: true,
  source: 'chrome',
  models: ['gemini-4-hydrogen'],
  pending: 0,
  consecutive_failures: 1,
}

describe('poolQuota cooldown resolution (#7)', () => {
  const now = Date.parse('2026-12-09T10:00:00Z')
  const twoMin = '2026-12-09T10:02:00Z'
  const twoHours = '2026-12-09T12:00:00Z'

  test('整号冷却长于单模型冷却时，按模型与按窗口均采用整号截止时刻与整号原因', () => {
    const account: Account = {
      ...baseAccount,
      cooldown_until: twoHours,
      cooldown_reason: 'challenge',
      model_cooldowns: [{ model: 'gemini-4-hydrogen', until: twoMin, reason: 'rate_limited' }],
    }
    expect(effectiveModelCooldown(account, 'gemini-4-hydrogen', now)).toEqual({
      until: Date.parse(twoHours),
      reason: 'challenge',
    })
    expect(earliestAccountRecovery(account, now)).toBe(Date.parse(twoHours))
  })

  test('单模型冷却长于整号冷却时，按模型取单模型截止时刻与原因，按窗口取整号截止时刻', () => {
    const account: Account = {
      ...baseAccount,
      cooldown_until: twoMin,
      cooldown_reason: 'rate_limited',
      model_cooldowns: [{ model: 'gemini-4-hydrogen', until: twoHours, reason: 'usage_limit' }],
    }
    expect(effectiveModelCooldown(account, 'gemini-4-hydrogen', now)).toEqual({
      until: Date.parse(twoHours),
      reason: 'usage_limit',
    })
    expect(earliestAccountRecovery(account, now)).toBe(Date.parse(twoMin))
  })
})

describe('summarizeWindow (#20)', () => {
  const now = Date.parse('2026-12-09T10:00:00Z')
  const past = '2026-12-09T09:50:00Z'
  const future = '2026-12-09T12:30:00Z'

  test('排除 auth_required 与 unavailable 的旧缓存，且忽略已过期的 reset_at', () => {
    const accounts: Account[] = [
      {
        ...baseAccount,
        account_id: 'acc-ready',
        state: 'ready',
        usage: {
          tier: 'Pro',
          tier_code: 2,
          current: { used_ratio: 0.6, reset_at: past },
          use_overage_ai_credits: false,
          fetched_at: past,
        },
      },
      {
        ...baseAccount,
        account_id: 'acc-authreq',
        state: 'auth_required',
        usage: {
          tier: 'Ultra',
          tier_code: 3,
          current: { used_ratio: 0, reset_at: future },
          use_overage_ai_credits: false,
          fetched_at: past,
        },
      },
      {
        ...baseAccount,
        account_id: 'acc-unavail',
        state: 'unavailable',
        usage: {
          tier: 'Free',
          tier_code: 1,
          current: { used_ratio: 0, reset_at: future },
          use_overage_ai_credits: false,
          fetched_at: past,
        },
      },
    ]
    const summary = summarizeWindow(accounts, 'current', '5h', now)
    expect(summary.eligible).toBe(1)
    expect(summary.withData).toBe(1)
    expect(summary.avgRemaining).toBeCloseTo(0.4, 6)
    expect(summary.earliestReset).toBe(0)
  })

  test('已用比例恰为 0.7 与 0.9 时按告警与错误色调判定，不受 1 - 0.7 浮点误差影响 (#27)', () => {
    expect(usedRatioTone(0.7)).toBe('warning')
    expect(remainingTone(remainingRatio({ used_ratio: 0.7, reset_at: future }))).toBe('warning')
    expect(usedRatioTone(0.9)).toBe('error')
    expect(remainingTone(remainingRatio({ used_ratio: 0.9, reset_at: future }))).toBe('error')
  })
})
