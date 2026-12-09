import { ChevronDown, ChevronRight } from 'lucide-react'
import { Fragment, useEffect, useMemo, useState } from 'react'
import { Link } from 'react-router'

import { Badge, Tag } from '@/components/ui/badge'
import { Collapse } from '@/components/ui/collapse'
import { HelpTip } from '@/components/ui/help-tip'
import { Meter } from '@/components/ui/meter'
import { Card, CardEmpty } from '@/components/ui/page'
import { Segmented } from '@/components/ui/segmented'
import { ErrorState, Loading } from '@/components/ui/states'
import { Tooltip } from '@/components/ui/tooltip'
import { tierLabel } from '@/features/accounts/list'
import {
  accountsMessages,
  accountStateMessages,
  cooldownReason,
  cooldownReasonMessages,
} from '@/features/accounts/messages'
import { useAccounts } from '@/features/accounts/queries'
import type { Account, UsageWindow } from '@/features/accounts/types'
import { stateTone } from '@/features/accounts/usage'
import { useModels } from '@/features/models/queries'
import { usageMessages } from '@/features/usage/messages'
import {
  earliestAccountRecovery,
  effectiveModelCooldown,
  isAccountCooling,
  remainingRatio,
  remainingTone,
  summarizeWindow,
  usedRatioTone,
} from '@/features/usage/poolQuota'
import { formatDateTime, formatPercent } from '@/lib/format'
import { fill, useI18n, useMessages } from '@/lib/i18n'
import { useNow } from '@/lib/time'

type QuotaView = 'window' | 'model'

interface ModelCoolingDetail {
  accountId: string
  label: string
  until: number
  reason: string
}

interface ModelPoolRow {
  id: string
  name: string
  total: number
  available: number
  cooling: number
  unavailable: number
  recovery: number
  details: ModelCoolingDetail[]
}

// useSmUp 返回当前视口是否不窄于 640px，用于同步展开行 colSpan 与隐藏列数量
function useSmUp() {
  const [smUp, setSmUp] = useState(() => window.matchMedia('(min-width: 640px)').matches)
  useEffect(() => {
    const media = window.matchMedia('(min-width: 640px)')
    const sync = () => {
      setSmUp(media.matches)
    }
    media.addEventListener('change', sync)
    return () => {
      media.removeEventListener('change', sync)
    }
  }, [])
  return smUp
}

// WindowCell 显示单个账号一个额度窗口的剩余比例条与重置时间提示
function WindowCell({
  window,
  label,
  now,
}: {
  window: UsageWindow | undefined
  label: string
  now: Date
}) {
  const am = useMessages(accountsMessages)
  const { language } = useI18n()
  if (!window) return <span className="text-foreground-subtle">—</span>
  const rem = remainingRatio(window)
  const tone = usedRatioTone(window.used_ratio)
  const resetText = fill(am.resetAt, {
    time: formatDateTime(new Date(window.reset_at), now, language),
  })
  return (
    <Tooltip label={resetText}>
      <div className="flex min-w-[120px] items-center gap-2">
        <div className="w-16 shrink-0">
          <Meter value={rem} tone={tone} label={label} />
        </div>
        <span
          className={
            'text-xs font-medium tabular-nums ' +
            (tone === 'error'
              ? 'text-error-text'
              : tone === 'warning'
                ? 'text-warning-text'
                : 'text-foreground')
          }
        >
          {formatPercent(rem, language)}
        </span>
      </div>
    </Tooltip>
  )
}

// PoolQuotaCard 是用量页的号池额度汇总：按额度窗口汇总全池 5 小时与每周剩余，或按模型列出可用、冷却与恢复时间
export function PoolQuotaCard() {
  const m = useMessages(usageMessages)
  const am = useMessages(accountsMessages)
  const sm = useMessages(accountStateMessages)
  const rm = useMessages(cooldownReasonMessages)
  const { language } = useI18n()
  const now = useNow(30_000)
  const nowMs = now.getTime()
  const accountsQuery = useAccounts()
  const modelsQuery = useModels()
  const accounts = useMemo(() => accountsQuery.data?.accounts ?? [], [accountsQuery.data?.accounts])
  const catalog = useMemo(() => modelsQuery.data?.models ?? [], [modelsQuery.data?.models])
  const [view, setView] = useState<QuotaView>('window')
  const [expanded, setExpanded] = useState<ReadonlySet<string>>(() => new Set())
  const [showAllModels, setShowAllModels] = useState(false)
  const smUp = useSmUp()

  const usableCount = useMemo(
    () =>
      accounts.filter(
        (account) =>
          account.enabled && account.state === 'ready' && !isAccountCooling(account, nowMs),
      ).length,
    [accounts, nowMs],
  )

  const windowSummaries = useMemo(
    () => [
      summarizeWindow(accounts, 'current', am.window5h, nowMs),
      summarizeWindow(accounts, 'weekly', am.windowWeekly, nowMs),
    ],
    [accounts, am.window5h, am.windowWeekly, nowMs],
  )

  const sortedAccounts = useMemo(() => {
    const rank = (account: Account) => {
      if (!account.enabled) return 3
      if (account.state === 'ready') return 0
      if (account.state === 'cooldown') return 1
      return 2
    }
    return [...accounts].sort((left, right) => {
      const stateDiff = rank(left) - rank(right)
      if (stateDiff !== 0) return stateDiff
      const leftRem = left.usage?.current ? remainingRatio(left.usage.current) : 2
      const rightRem = right.usage?.current ? remainingRatio(right.usage.current) : 2
      if (leftRem !== rightRem) return leftRem - rightRem
      return (left.email ?? left.account_id).localeCompare(right.email ?? right.account_id)
    })
  }, [accounts])

  const modelRows = useMemo<ModelPoolRow[]>(() => {
    const names = new Map(catalog.map((item) => [item.id, item.display_name || item.id]))
    const order = new Map(catalog.map((item, index) => [item.id, index]))
    const map = new Map<string, ModelPoolRow>()
    for (const account of accounts) {
      const accLabel = account.email ?? account.account_id
      for (const id of account.models) {
        let row = map.get(id)
        if (!row) {
          row = {
            id,
            name: names.get(id) ?? id,
            total: 0,
            available: 0,
            cooling: 0,
            unavailable: 0,
            recovery: 0,
            details: [],
          }
          map.set(id, row)
        }
        row.total += 1
        const cd = effectiveModelCooldown(account, id, nowMs)
        if (!account.enabled || (account.state !== 'ready' && account.state !== 'cooldown')) {
          row.unavailable += 1
        } else if (cd) {
          row.cooling += 1
          if (row.recovery === 0 || cd.until < row.recovery) row.recovery = cd.until
          row.details.push({
            accountId: account.account_id,
            label: accLabel,
            until: cd.until,
            reason: cd.reason,
          })
        } else {
          row.available += 1
        }
      }
    }
    const list = [...map.values()]
    for (const row of list) {
      row.details.sort((a, b) => a.until - b.until || a.label.localeCompare(b.label))
    }
    return list.sort(
      (left, right) =>
        right.cooling / right.total - left.cooling / left.total ||
        right.unavailable / right.total - left.unavailable / left.total ||
        (order.get(left.id) ?? Number.POSITIVE_INFINITY) -
          (order.get(right.id) ?? Number.POSITIVE_INFINITY) ||
        left.id.localeCompare(right.id),
    )
  }, [accounts, catalog, nowMs])

  const defaultModelLimit = 8
  const priorityModels = useMemo(
    () => modelRows.filter((row) => row.cooling > 0 || row.unavailable > 0),
    [modelRows],
  )
  const defaultShownCount = Math.max(defaultModelLimit, priorityModels.length)
  const collapsibleModels = modelRows.length > defaultShownCount
  const visibleModels = useMemo(() => {
    if (showAllModels || !collapsibleModels) return modelRows
    return modelRows.slice(0, defaultShownCount)
  }, [collapsibleModels, defaultShownCount, modelRows, showAllModels])
  const hiddenModelCount = modelRows.length - visibleModels.length

  const toggleRow = (id: string) => {
    setExpanded((current) => {
      const next = new Set(current)
      if (next.has(id)) next.delete(id)
      else next.add(id)
      return next
    })
  }

  return (
    <Card>
      <div className="flex flex-wrap items-center gap-3 border-b border-border px-5 py-3">
        <div className="mr-auto flex min-w-0 flex-wrap items-center gap-2">
          <h2 className="text-md font-semibold">{m.poolQuota}</h2>
          <HelpTip label={m.poolQuota}>{m.poolQuotaHelp}</HelpTip>
          {accounts.length > 0 && (
            <span className="text-xs text-foreground-muted tabular-nums">
              {fill(m.poolQuotaAccounts, { usable: usableCount, total: accounts.length })}
            </span>
          )}
        </div>
        {accounts.length > 0 && (
          <Segmented<QuotaView>
            label={m.poolQuotaView}
            value={view}
            onValueChange={setView}
            options={[
              { value: 'window', label: m.poolQuotaByWindow },
              { value: 'model', label: m.poolQuotaByModel },
            ]}
          />
        )}
      </div>

      {accountsQuery.isPending ? (
        <Loading label={m.loading} />
      ) : accountsQuery.isError ? (
        <ErrorState
          title={m.poolQuota}
          error={accountsQuery.error}
          retryLabel={m.retry}
          onRetry={() => void accountsQuery.refetch()}
        />
      ) : accounts.length === 0 ? (
        <CardEmpty>{m.poolQuotaEmpty}</CardEmpty>
      ) : view === 'window' ? (
        <div className="flex flex-col">
          <div className="grid grid-cols-1 gap-4 border-b border-border px-5 py-4 sm:grid-cols-2">
            {windowSummaries.map((summary) => {
              const tone =
                summary.avgRemaining === null ? 'info' : remainingTone(summary.avgRemaining)
              return (
                <div
                  key={summary.key}
                  className="flex flex-col gap-2 rounded-md border border-border bg-panel p-4"
                >
                  <div className="flex items-baseline justify-between gap-2">
                    <span className="text-sm font-medium">{summary.label}</span>
                    <span
                      className={
                        'text-lg font-semibold tabular-nums ' +
                        (summary.avgRemaining === null
                          ? 'text-foreground-subtle'
                          : tone === 'error'
                            ? 'text-error-text'
                            : tone === 'warning'
                              ? 'text-warning-text'
                              : 'text-foreground')
                      }
                    >
                      {summary.avgRemaining === null
                        ? '—'
                        : fill(m.poolQuotaRemaining, {
                            percent: formatPercent(summary.avgRemaining, language),
                          })}
                    </span>
                  </div>
                  <Meter value={summary.avgRemaining ?? 0} tone={tone} label={summary.label} />
                  <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-foreground-muted tabular-nums">
                    <span>
                      {fill(m.poolQuotaCovered, {
                        count: summary.withData,
                        total: summary.eligible,
                      })}
                    </span>
                    {summary.nearLimit > 0 && (
                      <span className="text-error-text">
                        {fill(m.poolQuotaLow, { count: summary.nearLimit })}
                      </span>
                    )}
                    {summary.earliestReset > 0 && (
                      <span>
                        {fill(m.poolQuotaReset, {
                          time: formatDateTime(new Date(summary.earliestReset), now, language),
                        })}
                      </span>
                    )}
                  </div>
                </div>
              )
            })}
          </div>
          <div className="max-h-[360px] [scrollbar-gutter:stable] overflow-auto">
            <table className="w-full border-collapse text-left text-sm">
              <thead className="sticky top-0 z-10 bg-surface text-xs text-foreground-muted">
                <tr>
                  <th scope="col" className="py-2 pr-3 pl-5 font-normal">
                    {m.account}
                  </th>
                  <th scope="col" className="px-3 py-2 font-normal">
                    {am.state}
                  </th>
                  <th scope="col" className="px-3 py-2 font-normal">
                    {am.window5h}
                  </th>
                  <th scope="col" className="px-3 py-2 font-normal">
                    {am.windowWeekly}
                  </th>
                  <th scope="col" className="py-2 pr-5 pl-3 font-normal">
                    {m.poolQuotaRecovery}
                  </th>
                </tr>
              </thead>
              <tbody>
                {sortedAccounts.map((account) => {
                  const label = account.email ?? account.account_id
                  const recovery = earliestAccountRecovery(account, nowMs)
                  return (
                    <tr
                      key={account.account_id}
                      className="border-t border-border hover:bg-hover/40"
                    >
                      <th scope="row" className="max-w-[260px] py-2 pr-3 pl-5 font-normal">
                        <div className="flex min-w-0 items-center gap-2">
                          <Tooltip overflow label={label}>
                            <Link
                              to={'/accounts/' + encodeURIComponent(account.account_id)}
                              className="min-w-0 truncate font-medium text-primary hover:underline"
                            >
                              {label}
                            </Link>
                          </Tooltip>
                          {account.tier && <Tag>{tierLabel(account.tier, am.tierFree)}</Tag>}
                        </div>
                      </th>
                      <td className="px-3 py-2 whitespace-nowrap">
                        <Badge tone={stateTone(account.state)}>{sm[account.state]}</Badge>
                      </td>
                      <td className="px-3 py-2">
                        <WindowCell window={account.usage?.current} label={am.window5h} now={now} />
                      </td>
                      <td className="px-3 py-2">
                        <WindowCell
                          window={account.usage?.weekly}
                          label={am.windowWeekly}
                          now={now}
                        />
                      </td>
                      <td className="py-2 pr-5 pl-3 text-xs whitespace-nowrap text-foreground-muted tabular-nums">
                        {recovery > 0 ? formatDateTime(new Date(recovery), now, language) : '—'}
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        </div>
      ) : modelRows.length === 0 ? (
        <CardEmpty>{m.poolQuotaNoModels}</CardEmpty>
      ) : (
        <div className="flex flex-col">
          <div className="max-h-[380px] [scrollbar-gutter:stable] overflow-auto">
            <table className="w-full border-collapse text-left text-sm">
              <thead className="sticky top-0 z-10 bg-surface text-xs text-foreground-muted">
                <tr>
                  <th scope="col" className="py-2 pr-3 pl-5 font-normal">
                    {m.model}
                  </th>
                  <th scope="col" className="px-3 py-2 font-normal">
                    {m.poolQuotaAvailable}
                  </th>
                  <th scope="col" className="px-3 py-2 text-right font-normal max-sm:hidden">
                    {m.poolQuotaCooling}
                  </th>
                  <th scope="col" className="py-2 pr-5 pl-3 font-normal">
                    {m.poolQuotaRecovery}
                  </th>
                </tr>
              </thead>
              <tbody>
                {visibleModels.map((row) => {
                  const expandable = row.details.length > 0
                  const open = expanded.has(row.id)
                  return (
                    <Fragment key={row.id}>
                      <tr
                        className={
                          'border-t border-border ' +
                          (expandable ? 'cursor-pointer hover:bg-hover/40' : '')
                        }
                        onClick={
                          expandable
                            ? () => {
                                toggleRow(row.id)
                              }
                            : undefined
                        }
                      >
                        <th scope="row" className="max-w-[320px] py-2 pr-3 pl-5 font-normal">
                          <div className="flex items-center gap-2">
                            {expandable ? (
                              <button
                                type="button"
                                aria-expanded={open}
                                aria-label={
                                  (open ? m.hideBreakdown : m.showBreakdown) + ': ' + row.name
                                }
                                onClick={(event) => {
                                  event.stopPropagation()
                                  toggleRow(row.id)
                                }}
                                className="flex size-5 shrink-0 items-center justify-center rounded-sm text-foreground-muted hover:bg-hover hover:text-foreground"
                              >
                                <ChevronRight
                                  size={14}
                                  aria-hidden
                                  className={'transition-transform ' + (open ? 'rotate-90' : '')}
                                />
                              </button>
                            ) : (
                              <span className="w-5 shrink-0" aria-hidden />
                            )}
                            <div className="min-w-0 flex-1">
                              <div className="truncate font-medium">{row.name}</div>
                              {row.name !== row.id && (
                                <code className="block truncate font-mono text-xs text-foreground-muted">
                                  {row.id}
                                </code>
                              )}
                            </div>
                          </div>
                        </th>
                        <td className="px-3 py-2 whitespace-nowrap">
                          <div className="flex items-center gap-2">
                            <div
                              className="flex h-2 w-16 shrink-0 gap-px overflow-hidden rounded-full bg-hover max-sm:hidden"
                              aria-hidden
                            >
                              {row.available > 0 && (
                                <span className="bg-success" style={{ flexGrow: row.available }} />
                              )}
                              {row.cooling > 0 && (
                                <span className="bg-warning" style={{ flexGrow: row.cooling }} />
                              )}
                              {row.unavailable > 0 && (
                                <span
                                  className="bg-disabled"
                                  style={{ flexGrow: row.unavailable }}
                                />
                              )}
                            </div>
                            <span className="text-xs tabular-nums">
                              <span
                                className={
                                  'font-semibold ' +
                                  (row.available === 0 ? 'text-error-text' : 'text-foreground')
                                }
                              >
                                {row.available}
                              </span>
                              <span className="text-foreground-muted"> / {row.total}</span>
                            </span>
                          </div>
                        </td>
                        <td
                          className={
                            'px-3 py-2 text-right text-xs tabular-nums max-sm:hidden ' +
                            (row.cooling > 0 ? 'text-warning-text' : 'text-foreground-subtle')
                          }
                        >
                          {row.cooling || '—'}
                        </td>
                        <td className="py-2 pr-5 pl-3 text-xs whitespace-nowrap text-foreground-muted tabular-nums">
                          {row.recovery > 0
                            ? formatDateTime(new Date(row.recovery), now, language)
                            : '—'}
                        </td>
                      </tr>
                      {expandable && (
                        <tr className="bg-panel">
                          <td colSpan={smUp ? 4 : 3} className="p-0">
                            <Collapse open={open}>
                              <ul className="flex flex-col gap-1 py-2 pr-5 pl-12 text-xs text-foreground-muted">
                                {row.details.map((detail) => (
                                  <li
                                    key={detail.accountId}
                                    className="flex flex-wrap items-center gap-x-3 gap-y-1"
                                  >
                                    <Link
                                      to={'/accounts/' + encodeURIComponent(detail.accountId)}
                                      className="font-medium text-primary hover:underline"
                                    >
                                      {detail.label}
                                    </Link>
                                    <Badge tone="warning">
                                      {cooldownReason(rm, detail.reason)}
                                    </Badge>
                                    <span className="tabular-nums">
                                      {fill(m.poolQuotaRecoversAt, {
                                        time: formatDateTime(new Date(detail.until), now, language),
                                      })}
                                    </span>
                                  </li>
                                ))}
                              </ul>
                            </Collapse>
                          </td>
                        </tr>
                      )}
                    </Fragment>
                  )
                })}
              </tbody>
            </table>
          </div>
          {collapsibleModels && (
            <button
              type="button"
              aria-expanded={showAllModels}
              onClick={() => {
                setShowAllModels((current) => !current)
              }}
              className="flex w-full items-center justify-center gap-1 border-t border-border px-4 py-2 text-xs text-foreground-muted hover:bg-hover/40 hover:text-foreground"
            >
              {showAllModels
                ? m.poolQuotaHideRest
                : fill(m.poolQuotaShowRest, { count: hiddenModelCount })}
              <ChevronDown
                size={14}
                aria-hidden
                className={'transition-transform ' + (showAllModels ? 'rotate-180' : '')}
              />
            </button>
          )}
        </div>
      )}
    </Card>
  )
}
