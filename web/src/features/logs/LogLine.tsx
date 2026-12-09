import { memo, type MouseEvent, useRef, useState } from 'react'

import type { LogRow } from '@/features/logs/filter'
import { timeFormat } from '@/features/logs/format'
import { LogMessage } from '@/features/logs/LogField'
import { RequestLogCard } from '@/features/logs/RequestLogCard'
import type { LogLevel } from '@/features/logs/types'
import { formatDateTime } from '@/lib/format'
import { useI18n } from '@/lib/i18n'

// levelClass 是各级别日志行的左侧色条与底色，警告与错误才有色条
const levelClass: Record<LogLevel, string> = {
  DEBUG: 'border-l-transparent text-foreground-muted',
  INFO: 'border-l-transparent',
  WARN: 'border-l-warning bg-warning-soft/60',
  ERROR: 'border-l-error bg-error-soft/60',
}

// levelText 是级别列的文字颜色
const levelText: Record<LogLevel, string> = {
  DEBUG: 'text-foreground-subtle',
  INFO: 'text-primary',
  WARN: 'text-warning-text',
  ERROR: 'text-error-text',
}

// LogTime 是日志行的时间，dated 为真时不是今天的日志带上月日
function LogTime({ time, dated }: { time: string; dated: boolean }) {
  const { language } = useI18n()
  const date = new Date(time)
  return (
    <time dateTime={time} className="font-mono text-sm text-foreground-subtle tabular-nums">
      {dated ? formatDateTime(date, new Date(), language) : timeFormat.format(date)}
    </time>
  )
}

// LogLine 渲染一行日志或请求卡片，请求卡片整行可点击展开，拖选文字与点击详情正文不触发切换；dated 为真时时间带上日期
export const LogLine = memo(
  function LogLine({
    row,
    account,
    dated = false,
    onExpand,
  }: {
    row: LogRow
    account: string
    dated?: boolean
    onExpand?: (element: HTMLElement) => void
  }) {
    const level = row.entry.level
    const isCard = row.entry.request !== undefined
    const [open, setOpen] = useState(false)
    const [rendered, setRendered] = useState(false)
    const rowRef = useRef<HTMLDivElement>(null)
    const toggle = () => {
      const next = !open
      setOpen(next)
      if (next) {
        setRendered(true)
        if (rowRef.current) onExpand?.(rowRef.current)
      }
    }
    const onClick = (event: MouseEvent<HTMLDivElement>) => {
      if (!isCard) return
      if (window.getSelection()?.toString()) return
      const target = event.target as HTMLElement | null
      if (target?.closest('a, button, input, select, textarea, [data-card-body]')) return
      toggle()
    }
    return (
      // eslint-disable-next-line jsx-a11y/click-events-have-key-events, jsx-a11y/no-static-element-interactions
      <div
        ref={rowRef}
        onClick={isCard ? onClick : undefined}
        className={
          'grid grid-cols-[auto_auto_minmax(0,1fr)] items-baseline gap-x-4 border-b border-l-2 border-b-border py-2 pr-5 pl-[18px] text-base select-text ' +
          levelClass[level] +
          (isCard ? ' cursor-pointer hover:bg-hover/40' : '')
        }
      >
        <LogTime time={row.events[0]?.time ?? row.entry.time} dated={dated} />
        <span className={'w-[44px] font-mono text-sm font-semibold ' + levelText[level]}>
          {level}
        </span>
        {isCard ? (
          <RequestLogCard
            row={row}
            account={account}
            open={open}
            rendered={rendered}
            onToggle={toggle}
          />
        ) : (
          <LogMessage
            source={row.entry.source}
            message={row.entry.message}
            fields={row.entry.fields}
          />
        )}
      </div>
    )
  },
  (prev, next) =>
    prev.row.entry === next.row.entry &&
    prev.row.events.length === next.row.events.length &&
    prev.account === next.account &&
    prev.dated === next.dated &&
    prev.onExpand === next.onExpand,
)
