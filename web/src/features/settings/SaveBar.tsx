import { useEffect } from 'react'
import { useBlocker } from 'react-router'

import { Button } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Tooltip } from '@/components/ui/tooltip'
import { settingsMessages } from '@/features/settings/messages'
import { useMessages } from '@/lib/i18n'

// SaveBar 是有未保存修改时浮在页面底部的保存栏：修改提示、放弃修改与保存，存在格式错误时不能保存
export function SaveBar({
  restart = false,
  invalid,
  saving,
  onDiscard,
  onSave,
}: {
  restart?: boolean
  invalid: boolean
  saving: boolean
  onDiscard: () => void
  onSave: () => void
}) {
  const m = useMessages(settingsMessages)
  return (
    <div
      role="region"
      aria-label={m.unsaved}
      className="sticky bottom-4 z-sticky flex w-full flex-wrap items-center justify-between gap-3 rounded-md border border-border bg-surface px-4 py-3 shadow-popover"
    >
      <span className="text-sm">
        {m.unsaved}
        {restart && <span className="ml-2 text-foreground-muted">· {m.restart}</span>}
      </span>
      <div className="flex items-center gap-2">
        <Button onClick={onDiscard}>{m.discard}</Button>
        <Tooltip label={invalid ? m.invalidSave : m.save}>
          <span>
            <Button variant="primary" loading={saving} disabled={invalid} onClick={onSave}>
              {m.save}
            </Button>
          </span>
        </Tooltip>
      </div>
    </div>
  )
}

// inSettings 判断路径是否位于设置页内，切换设置标签不触发离开确认
function inSettings(pathname: string) {
  return pathname === '/settings' || pathname.startsWith('/settings/')
}

// LeaveGuard 在有未保存改动时拦截离开当前页的站内跳转并询问是否离开，关闭或刷新标签页时由浏览器询问
export function LeaveGuard({ dirty }: { dirty: boolean }) {
  const m = useMessages(settingsMessages)
  const blocker = useBlocker(
    ({ currentLocation, nextLocation }) =>
      dirty &&
      currentLocation.pathname !== nextLocation.pathname &&
      !(inSettings(currentLocation.pathname) && inSettings(nextLocation.pathname)),
  )
  useEffect(() => {
    if (!dirty) return
    const warn = (event: BeforeUnloadEvent) => {
      event.preventDefault()
    }
    window.addEventListener('beforeunload', warn)
    return () => {
      window.removeEventListener('beforeunload', warn)
    }
  }, [dirty])
  return (
    <Dialog
      open={blocker.state === 'blocked'}
      onOpenChange={(open) => {
        if (!open) blocker.reset?.()
      }}
    >
      <DialogContent
        title={m.leaveTitle}
        description={m.leaveHint}
        closeLabel={m.stay}
        footer={
          <>
            <Button
              variant="secondary"
              onClick={() => {
                blocker.reset?.()
              }}
            >
              {m.stay}
            </Button>
            <Button
              variant="destructive"
              onClick={() => {
                blocker.proceed?.()
              }}
            >
              {m.leave}
            </Button>
          </>
        }
      />
    </Dialog>
  )
}
