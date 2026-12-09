import type { Account, UsageWindow } from '@/features/accounts/types'

// remainingRatio 把窗口已用比例换算为 [0, 1] 内的剩余比例
export function remainingRatio(window: UsageWindow): number {
  return Math.min(1, Math.max(0, 1 - window.used_ratio))
}

// usedRatioTone 按已用比例给出进度条语气，避免 1 - 0.7 浮点误差导致告警色不一致
export function usedRatioTone(usedRatio: number): 'info' | 'warning' | 'error' {
  if (usedRatio >= 0.9 - 1e-9) return 'error'
  if (usedRatio >= 0.7 - 1e-9) return 'warning'
  return 'info'
}

// remainingTone 按剩余比例给出进度条语气
export function remainingTone(remaining: number): 'info' | 'warning' | 'error' {
  return usedRatioTone(1 - remaining)
}

// isAccountCooling 判断账号在当前时刻是否处于整号冷却中
export function isAccountCooling(account: Account, nowMs: number): boolean {
  return Boolean(account.cooldown_until && Date.parse(account.cooldown_until) > nowMs)
}

// effectiveModelCooldown 返回账号在指定模型上的生效冷却截止时间与原因；整号与单模型同时冷却时取较晚者与对应原因，与后端调度一致
export function effectiveModelCooldown(
  account: Account,
  modelId: string,
  nowMs: number,
): { until: number; reason: string } | null {
  const accUntil = account.cooldown_until ? Date.parse(account.cooldown_until) : Number.NaN
  const hasAcc = Number.isFinite(accUntil) && accUntil > nowMs
  const modelCd = account.model_cooldowns?.find(
    (item) => item.model === modelId && Date.parse(item.until) > nowMs,
  )
  const modelUntil = modelCd ? Date.parse(modelCd.until) : Number.NaN
  const hasModel = Number.isFinite(modelUntil) && modelUntil > nowMs
  if (hasAcc && hasModel) {
    return accUntil >= modelUntil
      ? { until: accUntil, reason: account.cooldown_reason ?? '' }
      : { until: modelUntil, reason: modelCd?.reason ?? '' }
  }
  if (hasAcc) return { until: accUntil, reason: account.cooldown_reason ?? '' }
  if (hasModel) return { until: modelUntil, reason: modelCd?.reason ?? '' }
  return null
}

// earliestAccountRecovery 返回账号当前恢复可调度的时间毫秒值：整号冷却中返回整号冷却截止时刻，否则返回单模型冷却的最早结束时刻
export function earliestAccountRecovery(account: Account, nowMs: number): number {
  if (account.cooldown_until) {
    const accUntil = Date.parse(account.cooldown_until)
    if (Number.isFinite(accUntil) && accUntil > nowMs) return accUntil
  }
  let earliest = 0
  for (const item of account.model_cooldowns ?? []) {
    const t = Date.parse(item.until)
    if (Number.isFinite(t) && t > nowMs && (earliest === 0 || t < earliest)) earliest = t
  }
  return earliest
}

export interface WindowSummary {
  key: 'current' | 'weekly'
  label: string
  withData: number
  eligible: number
  avgRemaining: number | null
  nearLimit: number
  earliestReset: number
}

// summarizeWindow 汇总可调度账号（就绪或冷却中）在单个时间窗口上的平均剩余比例、低余量账号数与最早未来重置时刻
export function summarizeWindow(
  accounts: Account[],
  key: 'current' | 'weekly',
  label: string,
  nowMs: number,
): WindowSummary {
  const eligible = accounts.filter(
    (account) => account.enabled && (account.state === 'ready' || account.state === 'cooldown'),
  )
  let sum = 0
  let withData = 0
  let nearLimit = 0
  let earliestReset = 0
  for (const account of eligible) {
    const win = account.usage?.[key]
    if (!win) continue
    const rem = remainingRatio(win)
    sum += rem
    withData += 1
    if (win.used_ratio >= 0.9 - 1e-9) nearLimit += 1
    const resetMs = Date.parse(win.reset_at)
    if (
      Number.isFinite(resetMs) &&
      resetMs > nowMs &&
      (earliestReset === 0 || resetMs < earliestReset)
    ) {
      earliestReset = resetMs
    }
  }
  return {
    key,
    label,
    withData,
    eligible: eligible.length,
    avgRemaining: withData > 0 ? sum / withData : null,
    nearLimit,
    earliestReset,
  }
}
