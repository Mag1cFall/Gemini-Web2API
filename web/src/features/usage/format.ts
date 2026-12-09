import { useMemo } from 'react'

import { requestStateMessages } from '@/features/requests/messages'
import { usageMessages } from '@/features/usage/messages'
import { protocolLabels } from '@/features/usage/model'
import type { UsageGroupDimension } from '@/features/usage/types'
import {
  formatCompact,
  formatDuration,
  formatNumber,
  formatPercent,
  formatRelative,
  formatUsd,
} from '@/lib/format'
import { type Language, useI18n, useMessages } from '@/lib/i18n'

// dateFormats 与 numberFormats 按语言缓存 Intl 格式化器，避免每次格式化重复构造
const dateFormats = new Map<string, Intl.DateTimeFormat>()
const numberFormats = new Map<string, Intl.NumberFormat>()

function cachedDateFormat(language: Language, kind: string, options: Intl.DateTimeFormatOptions) {
  const key = `${language}:${kind}`
  let format = dateFormats.get(key)
  if (!format) {
    format = new Intl.DateTimeFormat(language, options)
    dateFormats.set(key, format)
  }
  return format
}

function cachedNumberFormat(language: Language, digits: number) {
  const key = `${language}:${String(digits)}`
  let format = numberFormats.get(key)
  if (!format) {
    format = new Intl.NumberFormat(language, {
      minimumFractionDigits: digits,
      maximumFractionDigits: digits,
    })
    numberFormats.set(key, format)
  }
  return format
}

// useUsageFormat 返回随界面语言变化的数字、耗时、时间与维度取值格式
export function useUsageFormat() {
  const { language } = useI18n()
  const m = useMessages(usageMessages)
  const states: Record<string, string> = useMessages(requestStateMessages)

  return useMemo(() => {
    const dtNoSec = cachedDateFormat(language, 'dt', {
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      hour12: false,
    })
    const dtSec = cachedDateFormat(language, 'dts', {
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      second: '2-digit',
      hour12: false,
    })
    const clockFmt = cachedDateFormat(language, 'clock', {
      hour: '2-digit',
      minute: '2-digit',
      second: '2-digit',
      hour12: false,
    })
    const dayFmt = cachedDateFormat(language, 'day', { month: '2-digit', day: '2-digit' })
    const hmFmt = cachedDateFormat(language, 'hm', {
      hour: '2-digit',
      minute: '2-digit',
      hour12: false,
    })
    const dateTime = (value: string | Date, seconds = false) =>
      (seconds ? dtSec : dtNoSec).format(value instanceof Date ? value : new Date(value))
    const dimensionLabels: Record<UsageGroupDimension, string> = {
      model: m.model,
      account: m.account,
      api_key: m.apiKey,
      protocol: m.protocol,
      state: m.state,
      status: m.status,
    }
    const emptyLabels: Record<UsageGroupDimension, string> = {
      model: m.noModel,
      account: m.noAccount,
      api_key: m.noApiKey,
      protocol: m.noProtocol,
      state: m.noState,
      status: m.noStatus,
    }
    return {
      dimensionLabels,
      compact: (value: number) => formatCompact(value, language),
      integer: (value: number) => formatNumber(value, language),
      decimal: (value: number, digits = 1) => cachedNumberFormat(language, digits).format(value),
      usd: (value: number) => formatUsd(value, language),
      percent: (value: number | null) => (value === null ? '—' : formatPercent(value, language)),
      duration: (milliseconds: number) =>
        milliseconds > 0 ? formatDuration(milliseconds, language) : '—',
      dateTime,
      clock: (value: Date) => clockFmt.format(value),
      ago: (value: string, now: Date) => formatRelative(new Date(value), now, language),
      // bucketLabel 按分桶粒度格式化横轴时间，跨天的分钟与小时分桶带日期
      bucketLabel: (at: string, bucketSeconds: number, multiDay: boolean) => {
        const date = new Date(at)
        if (bucketSeconds >= 86_400) return dayFmt.format(date)
        const time = hmFmt.format(date)
        return multiDay ? `${dayFmt.format(date)} ${time}` : time
      },
      // label 返回维度取值的显示名，空取值写为“无 + 维度名”，API key 以服务端返回的掩码显示
      label: (
        dimension: UsageGroupDimension,
        key: string,
        apiKeyLabels?: Record<string, string>,
      ) => {
        if (key === '') return emptyLabels[dimension]
        if (dimension === 'api_key') return apiKeyLabels?.[key] ?? '••••'
        if (dimension === 'protocol') return protocolLabels[key] ?? key
        if (dimension === 'state') return states[key] ?? key
        return key
      },
    }
  }, [language, m, states])
}

// UsageFormat 是 useUsageFormat 返回的格式函数
export type UsageFormat = ReturnType<typeof useUsageFormat>
