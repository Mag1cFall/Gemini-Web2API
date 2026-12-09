import { cva } from 'class-variance-authority'
import { X } from 'lucide-react'
import { Slot } from 'radix-ui'
import {
  createContext,
  type MouseEvent,
  type PointerEvent,
  type ReactNode,
  useContext,
  useEffect,
  useId,
  useRef,
  useState,
} from 'react'
import { createPortal } from 'react-dom'

import { Tooltip } from '@/components/ui/tooltip'

interface DialogContextValue {
  open: boolean
  setOpen: (next: boolean) => void
}

const DialogContext = createContext<DialogContextValue | null>(null)

// modalLayerStack 维护全部已打开模态层（对话框与抽屉）的叠放顺序，只有最顶层响应键盘事件
const modalLayerStack: symbol[] = []

// hasOpenModal 判断当前是否存在打开中的模态层（对话框或窄屏抽屉）
export function hasOpenModal() {
  return modalLayerStack.length > 0
}

// shouldBackdropDismiss 判断遮罩点击是否应关闭当前模态层：仅主按键、未被拦截且不存在已展开弹出层时关闭
export function shouldBackdropDismiss(event: PointerEvent<HTMLElement>) {
  return (
    event.button === 0 &&
    !event.defaultPrevented &&
    document.querySelector('[data-radix-popper-content-wrapper]') === null
  )
}

// enterModalLayer 登记一层模态浮层并返回顶层判断与清理函数，首个模态层打开时为 #root 设置 aria-hidden
export function enterModalLayer() {
  const token = Symbol('modal')
  modalLayerStack.push(token)
  if (modalLayerStack.length === 1) {
    document.getElementById('root')?.setAttribute('aria-hidden', 'true')
  }
  return {
    isTop: () => modalLayerStack[modalLayerStack.length - 1] === token,
    leave: () => {
      const index = modalLayerStack.indexOf(token)
      if (index !== -1) modalLayerStack.splice(index, 1)
      if (modalLayerStack.length === 0) {
        document.getElementById('root')?.removeAttribute('aria-hidden')
      }
    },
  }
}

// focusableSelector 匹配对话框内可获得焦点的交互控件
const focusableSelector =
  'input:not([disabled]):not([type="hidden"]), textarea:not([disabled]), select:not([disabled]), button:not([disabled]), a[href], [tabindex]:not([tabindex="-1"])'

// trapTabKey 在 Tab 到达边界时把焦点循环在容器内，不干扰外部浮层
export function trapTabKey(container: HTMLElement, event: KeyboardEvent) {
  if (event.key !== 'Tab') return
  const active = document.activeElement
  if (active instanceof HTMLElement && active.closest('[data-radix-popper-content-wrapper]')) {
    return
  }
  const nodes = [...container.querySelectorAll<HTMLElement>(focusableSelector)].filter(
    (el) => el.offsetParent !== null || el === active,
  )
  if (nodes.length === 0) {
    event.preventDefault()
    container.focus({ preventScroll: true })
    return
  }
  const first = nodes[0]
  const last = nodes[nodes.length - 1]
  if (!first || !last) return
  if (event.shiftKey) {
    if (active === first || active === container || !container.contains(active)) {
      event.preventDefault()
      last.focus({ preventScroll: true })
    }
  } else if (active === last || !container.contains(active)) {
    event.preventDefault()
    first.focus({ preventScroll: true })
  }
}

// Dialog 管理对话框的开关状态，支持受控与非受控用法
export function Dialog({
  open: controlledOpen,
  defaultOpen = false,
  onOpenChange,
  children,
}: {
  open?: boolean
  defaultOpen?: boolean
  onOpenChange?: (open: boolean) => void
  children: ReactNode
}) {
  const [uncontrolledOpen, setUncontrolledOpen] = useState(defaultOpen)
  const open = controlledOpen ?? uncontrolledOpen
  const setOpen = (next: boolean) => {
    if (controlledOpen === undefined) setUncontrolledOpen(next)
    onOpenChange?.(next)
  }
  return <DialogContext value={{ open, setOpen }}>{children}</DialogContext>
}

// DialogTrigger 点击后打开所属对话框
export function DialogTrigger({
  asChild = false,
  children,
}: {
  asChild?: boolean
  children: ReactNode
}) {
  const ctx = useContext(DialogContext)
  const onClick = (event: MouseEvent<HTMLElement>) => {
    if (!event.defaultPrevented) ctx?.setOpen(true)
  }
  if (asChild) {
    return <Slot.Slot onClick={onClick}>{children}</Slot.Slot>
  }
  return (
    <button type="button" onClick={onClick}>
      {children}
    </button>
  )
}

// DialogClose 点击后关闭所属对话框
export function DialogClose({
  asChild = false,
  children,
}: {
  asChild?: boolean
  children: ReactNode
}) {
  const ctx = useContext(DialogContext)
  const onClick = (event: MouseEvent<HTMLElement>) => {
    if (!event.defaultPrevented) ctx?.setOpen(false)
  }
  if (asChild) {
    return <Slot.Slot onClick={onClick}>{children}</Slot.Slot>
  }
  return (
    <button type="button" onClick={onClick}>
      {children}
    </button>
  )
}

// usePresence 在 open 从真变假时保留节点至退场动画结束（默认 120ms 与 --duration-fast 一致），不读取 getComputedStyle 避免同步样式重算
export function usePresence(open: boolean, durationMs = 120) {
  const [exiting, setExiting] = useState(false)
  const [prevOpen, setPrevOpen] = useState(open)
  if (open !== prevOpen) {
    setPrevOpen(open)
    setExiting(!open)
  }
  useEffect(() => {
    if (open || !exiting) return
    const reduced = window.matchMedia('(prefers-reduced-motion: reduce)').matches
    const timer = setTimeout(
      () => {
        setExiting(false)
      },
      reduced ? 1 : durationMs,
    )
    return () => {
      clearTimeout(timer)
    }
  }, [open, exiting, durationMs])
  return open || exiting
}

// contentVariants 是视口居中的对话框，区分普通与加宽两种宽度
const contentVariants = cva(
  'relative flex max-h-dialog w-full flex-col rounded-md bg-surface text-foreground shadow-modal focus:outline-none data-[state=closed]:pointer-events-none data-[state=closed]:animate-pop-out data-[state=open]:animate-pop-in',
  { variants: { width: { normal: 'max-w-dialog', wide: 'max-w-dialog-wide' } } },
)

// DialogContent 是视口居中、带遮罩、标题栏与关闭按钮的对话框，焦点锁定在对话框内，内容超出时在对话框内滚动，没有 children 时只有标题、说明与按钮；focusContent 为真时打开后焦点落在对话框本身，否则优先落到主体或底栏首个可交互控件而不落在关闭按钮上
export function DialogContent({
  title,
  description,
  wide = false,
  focusContent = false,
  closeLabel,
  footer,
  children,
}: {
  title: ReactNode
  description?: ReactNode
  wide?: boolean
  focusContent?: boolean
  closeLabel: string
  footer?: ReactNode
  children?: ReactNode
}) {
  const ctx = useContext(DialogContext)
  const open = ctx?.open ?? false
  const mounted = usePresence(open)
  const setOpenRef = useRef(ctx?.setOpen)
  const titleId = useId()
  const descId = useId()
  const content = useRef<HTMLDivElement>(null)
  const body = useRef<HTMLDivElement>(null)
  const actions = useRef<HTMLElement>(null)

  useEffect(() => {
    setOpenRef.current = ctx?.setOpen
  }, [ctx?.setOpen])

  useEffect(() => {
    if (!open) return
    const layer = enterModalLayer()
    const previousFocus =
      document.activeElement instanceof HTMLElement ? document.activeElement : null

    const target = focusContent
      ? content.current
      : (body.current?.querySelector<HTMLElement>(focusableSelector) ??
        actions.current?.querySelector<HTMLElement>(focusableSelector) ??
        content.current)
    target?.focus({ preventScroll: true })

    const onKeyDown = (event: KeyboardEvent) => {
      if (!layer.isTop()) return
      if (event.key === 'Escape') {
        if (event.defaultPrevented || event.isComposing) return
        event.preventDefault()
        setOpenRef.current?.(false)
        return
      }
      if (content.current) trapTabKey(content.current, event)
    }
    document.addEventListener('keydown', onKeyDown)

    return () => {
      document.removeEventListener('keydown', onKeyDown)
      layer.leave()
      if (previousFocus?.isConnected) {
        previousFocus.focus({ preventScroll: true })
      }
    }
  }, [open, focusContent])

  if (!mounted) return null
  const state = open ? 'open' : 'closed'
  return createPortal(
    <div
      data-state={state}
      className="fixed inset-0 z-modal flex items-center justify-center p-4 data-[state=closed]:pointer-events-none"
    >
      <div
        aria-hidden
        data-state={state}
        onPointerDown={(event) => {
          if (shouldBackdropDismiss(event)) ctx?.setOpen(false)
        }}
        className="absolute inset-0 bg-overlay data-[state=closed]:pointer-events-none data-[state=closed]:animate-fade-out data-[state=open]:animate-fade-in"
      />
      <div
        ref={content}
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        aria-describedby={descId}
        data-state={state}
        tabIndex={-1}
        className={contentVariants({ width: wide ? 'wide' : 'normal' })}
      >
        <header className="flex min-h-12 shrink-0 items-start gap-4 px-6 pt-4">
          <div className="min-w-0 flex-1 py-1">
            <h2 id={titleId} className="text-md font-semibold break-words">
              {title}
            </h2>
            {description ? (
              <div id={descId} className="mt-1 text-sm text-foreground-muted">
                {description}
              </div>
            ) : (
              <p id={descId} className="sr-only">
                {title}
              </p>
            )}
          </div>
          <Tooltip label={closeLabel}>
            <button
              type="button"
              aria-label={closeLabel}
              onClick={() => {
                ctx?.setOpen(false)
              }}
              className="-mr-2 flex size-control shrink-0 items-center justify-center rounded-md text-foreground-muted hover:bg-hover active:bg-nav-active pointer-coarse:size-touch"
            >
              <X size={20} aria-hidden />
            </button>
          </Tooltip>
        </header>
        {children && (
          <div ref={body} className="min-h-0 flex-1 overflow-y-auto px-6 py-4">
            {children}
          </div>
        )}
        {footer && (
          <footer
            ref={actions}
            className={`flex shrink-0 flex-wrap justify-end gap-3 px-6 pb-6 ${children ? 'pt-2' : 'pt-6'}`}
          >
            {footer}
          </footer>
        )}
      </div>
    </div>,
    document.body,
  )
}
