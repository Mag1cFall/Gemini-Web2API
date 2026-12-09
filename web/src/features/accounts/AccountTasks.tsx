import { useMutation, useQueryClient } from '@tanstack/react-query'
import { CircleAlert, CircleCheck, LoaderCircle, X } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'

import { appMessages } from '@/app/messages'
import { Badge, type BadgeTone } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { ClampList, ClampText } from '@/components/ui/clamp'
import { toast } from '@/components/ui/toast'
import { Tooltip } from '@/components/ui/tooltip'
import { importMessages, taskMessages } from '@/features/accounts/messages'
import {
  accountsKey,
  chromeProfilesKey,
  tasksKey,
  useAccountTasks,
} from '@/features/accounts/queries'
import type { AccountTask, AccountTaskItem } from '@/features/accounts/types'
import { api } from '@/lib/api'
import { fill, serverText, useMessages } from '@/lib/i18n'

// autoDismissMs 是成功任务自动关闭前的显示时长，单位毫秒
const autoDismissMs = 12_000

// itemTones 是任务中账号各状态的标签颜色
const itemTones: Record<AccountTaskItem['state'], BadgeTone> = {
  pending: 'neutral',
  running: 'info',
  done: 'success',
  failed: 'error',
}

// TaskIcon 是任务状态的图标
function TaskIcon({ state }: { state: AccountTask['state'] }) {
  if (state === 'running') {
    return <LoaderCircle size={16} aria-hidden className="shrink-0 animate-spin text-primary" />
  }
  if (state === 'done') {
    return <CircleCheck size={16} aria-hidden className="shrink-0 text-success" />
  }
  return <CircleAlert size={16} aria-hidden className="shrink-0 text-error" />
}

// TaskCard 渲染单条导入任务；全部成功时倒计时 12 秒自动关闭并显示剩余时间条，悬停、聚焦或标签页不可见时暂停
function TaskCard({ task, onDismiss }: { task: AccountTask; onDismiss: (id: string) => void }) {
  const m = useMessages(taskMessages)
  const im = useMessages(importMessages)
  const autoDismiss = task.state === 'done' && task.items.every((item) => item.state === 'done')
  const barRef = useRef<HTMLSpanElement>(null)
  const animationRef = useRef<Animation | null>(null)
  const dismissRef = useRef(onDismiss)
  useEffect(() => {
    dismissRef.current = onDismiss
  }, [onDismiss])
  const [hovered, setHovered] = useState(false)
  const [focused, setFocused] = useState(false)
  const [visible, setVisible] = useState(() => document.visibilityState === 'visible')
  const paused = hovered || focused || !visible
  const pausedRef = useRef(paused)
  useEffect(() => {
    pausedRef.current = paused
  }, [paused])

  useEffect(() => {
    const onVisibility = () => {
      setVisible(document.visibilityState === 'visible')
    }
    document.addEventListener('visibilitychange', onVisibility)
    return () => {
      document.removeEventListener('visibilitychange', onVisibility)
    }
  }, [])

  useEffect(() => {
    const bar = barRef.current
    if (!autoDismiss || !bar) return
    const animation = bar.animate([{ transform: 'scaleX(1)' }, { transform: 'scaleX(0)' }], {
      duration: autoDismissMs,
      easing: 'linear',
      fill: 'forwards',
    })
    animationRef.current = animation
    if (pausedRef.current) animation.pause()
    animation.onfinish = () => {
      if (animationRef.current === animation) dismissRef.current(task.id)
    }
    return () => {
      animation.onfinish = null
      animation.cancel()
      if (animationRef.current === animation) animationRef.current = null
    }
  }, [autoDismiss, task.id])

  useEffect(() => {
    const animation = animationRef.current
    if (!animation) return
    if (paused) animation.pause()
    else animation.play()
  }, [paused])

  const finished = task.items.filter(
    (item) => item.state === 'done' || item.state === 'failed',
  ).length
  return (
    // eslint-disable-next-line jsx-a11y/no-noninteractive-element-interactions
    <li
      onPointerEnter={() => {
        setHovered(true)
      }}
      onPointerLeave={() => {
        setHovered(false)
      }}
      onFocus={() => {
        setFocused(true)
      }}
      onBlur={(event) => {
        setFocused(event.currentTarget.contains(event.relatedTarget))
      }}
      className="pointer-events-auto relative overflow-hidden rounded-md border border-border bg-surface px-4 py-3 shadow-popover"
    >
      <div className="flex items-center gap-2">
        <TaskIcon state={task.state} />
        <span className="min-w-0 flex-1 truncate text-base font-medium">
          {task.kind === 'chrome'
            ? im.chromeTitle
            : task.kind === 'browser'
              ? im.browserTitle
              : im.cookieTitle}
        </span>
        <span className="text-xs text-foreground-muted tabular-nums">
          {String(finished) + '/' + String(task.items.length)}
        </span>
        <div className="ml-auto grid shrink-0 place-items-center">
          <span
            aria-hidden
            className="invisible inline-flex h-[28px] items-center border border-transparent px-3 text-sm whitespace-nowrap [grid-area:1/1]"
          >
            {m.cancel}
          </span>
          {task.state === 'running' ? (
            <Button
              size="sm"
              className="w-full [grid-area:1/1]"
              onClick={() => {
                onDismiss(task.id)
              }}
            >
              {m.cancel}
            </Button>
          ) : (
            <Tooltip label={m.close}>
              <Button
                variant="ghost"
                size="icon"
                className="size-[28px] justify-self-end [grid-area:1/1]"
                aria-label={m.close}
                onClick={() => {
                  onDismiss(task.id)
                }}
              >
                <X size={16} aria-hidden />
              </Button>
            </Tooltip>
          )}
        </div>
      </div>
      <ClampList className="mt-2 flex flex-col gap-1 border-t border-border pt-2">
        {task.items.map((item) => (
          <li key={item.label} className="flex min-h-[22px] flex-wrap items-center gap-x-2 gap-y-1">
            <Tooltip overflow label={item.label}>
              <span className="min-w-0 truncate text-sm">{item.label}</span>
            </Tooltip>
            <Badge tone={itemTones[item.state]}>{m[item.state]}</Badge>
            {item.error && (
              <div className="w-full">
                <ClampText className="text-xs break-words text-error-text">
                  {serverText(item.error)}
                </ClampText>
              </div>
            )}
          </li>
        ))}
      </ClampList>
      {autoDismiss && (
        <span
          ref={barRef}
          aria-hidden
          className="pointer-events-none absolute inset-x-0 bottom-0 h-[2px] origin-left bg-primary/60"
        />
      )}
    </li>
  )
}

// AccountTasks 以右下角浮层列出在服务端运行的导入账号任务，任务结束时刷新账号与 Chrome 列表，全部成功 12 秒后自动关闭且不引起页面位移
export function AccountTasks() {
  const m = useMessages(taskMessages)
  const app = useMessages(appMessages)
  const client = useQueryClient()
  const tasks = useAccountTasks().data
  const running = useRef<string[]>([])
  useEffect(() => {
    if (!tasks) return
    const current = tasks.filter((task) => task.state === 'running').map((task) => task.id)
    if (running.current.some((id) => !current.includes(id))) {
      void client.invalidateQueries({ queryKey: accountsKey })
      void client.invalidateQueries({ queryKey: chromeProfilesKey })
    }
    running.current = current
  }, [tasks, client])
  const dismiss = useMutation({
    mutationFn: (id: string) => api('/api/accounts/tasks/' + id, { method: 'DELETE' }),
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: tasksKey })
    },
    onError: (error, id) => {
      const running = tasks?.find((task) => task.id === id)?.state === 'running'
      toast({
        tone: 'error',
        title: fill(app.actionFailed, { action: running ? m.cancel : m.close }),
        detail: error.message,
      })
    },
  })
  if (!tasks || tasks.length === 0) return null
  return (
    <ul
      aria-label={m.tasks}
      className="pointer-events-none fixed right-4 bottom-4 z-overlay flex max-h-[260px] w-[min(420px,calc(100vw-32px))] flex-col gap-2 overflow-y-auto"
    >
      {tasks.map((task) => (
        <TaskCard
          key={task.id}
          task={task}
          onDismiss={(id) => {
            dismiss.mutate(id)
          }}
        />
      ))}
    </ul>
  )
}
