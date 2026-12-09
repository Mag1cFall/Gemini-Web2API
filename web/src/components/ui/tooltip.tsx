import { Slot } from 'radix-ui'
import {
  type HTMLAttributes,
  type ReactNode,
  type Ref,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
} from 'react'
import { createPortal } from 'react-dom'

type Side = 'top' | 'bottom' | 'left' | 'right'

interface ActiveTooltip {
  target: HTMLElement
  label: ReactNode
  side: Side
}

// delayMs 与 skipDelayMs 保持与既有提示一致的出现与连续切换延迟
const delayMs = 400
const skipDelayMs = 200
const sideOffset = 8
const collisionPadding = 8

let active: ActiveTooltip | null = null
let pendingTarget: HTMLElement | null = null
let openTimer: ReturnType<typeof setTimeout> | undefined
let lastClosedAt = 0
const listeners = new Set<() => void>()

function emit() {
  for (const listener of listeners) listener()
}

function clearTimer() {
  if (openTimer !== undefined) {
    clearTimeout(openTimer)
    openTimer = undefined
  }
  pendingTarget = null
}

function showTooltip(target: HTMLElement, label: ReactNode, side: Side, overflow: boolean) {
  if (label === undefined || label === null || label === '' || label === false) return
  if (overflow && target.scrollWidth <= target.clientWidth + 1) return
  clearTimer()
  const now = Date.now()
  const immediate = active !== null || now - lastClosedAt < skipDelayMs
  if (immediate) {
    active = { target, label, side }
    emit()
    return
  }
  pendingTarget = target
  openTimer = setTimeout(() => {
    openTimer = undefined
    if (pendingTarget !== target || !target.isConnected) return
    pendingTarget = null
    active = { target, label, side }
    emit()
  }, delayMs)
}

function hideTooltip(target?: HTMLElement) {
  if (target && pendingTarget === target) clearTimer()
  if (active && (!target || active.target === target)) {
    active = null
    lastClosedAt = Date.now()
    emit()
  }
}

function syncActiveLabel(target: HTMLElement | null, label: ReactNode, side: Side) {
  if (!target || active?.target !== target) return
  if (label === undefined || label === null || label === '' || label === false) {
    hideTooltip(target)
    return
  }
  if (active.label !== label || active.side !== side) {
    active = { target, label, side }
    emit()
  }
}

function computePosition(
  anchor: DOMRect,
  tip: DOMRect,
  preferred: Side,
): { left: number; top: number } {
  const vw = window.innerWidth
  const vh = window.innerHeight
  let side = preferred
  if (side === 'bottom' && anchor.bottom + sideOffset + tip.height + collisionPadding > vh) {
    if (anchor.top - sideOffset - tip.height >= collisionPadding) side = 'top'
  } else if (side === 'top' && anchor.top - sideOffset - tip.height < collisionPadding) {
    if (anchor.bottom + sideOffset + tip.height + collisionPadding <= vh) side = 'bottom'
  } else if (side === 'right' && anchor.right + sideOffset + tip.width + collisionPadding > vw) {
    if (anchor.left - sideOffset - tip.width >= collisionPadding) side = 'left'
  } else if (side === 'left' && anchor.left - sideOffset - tip.width < collisionPadding) {
    if (anchor.right + sideOffset + tip.width + collisionPadding <= vw) side = 'right'
  }

  let left: number
  let top: number
  if (side === 'bottom') {
    left = anchor.left + (anchor.width - tip.width) / 2
    top = anchor.bottom + sideOffset
  } else if (side === 'top') {
    left = anchor.left + (anchor.width - tip.width) / 2
    top = anchor.top - sideOffset - tip.height
  } else if (side === 'right') {
    left = anchor.right + sideOffset
    top = anchor.top + (anchor.height - tip.height) / 2
  } else {
    left = anchor.left - sideOffset - tip.width
    top = anchor.top + (anchor.height - tip.height) / 2
  }

  left = Math.max(collisionPadding, Math.min(vw - tip.width - collisionPadding, left))
  top = Math.max(collisionPadding, Math.min(vh - tip.height - collisionPadding, top))
  return { left: Math.round(left), top: Math.round(top) }
}

// TooltipOverlay 是全局共用的单个提示浮层，仅在有悬停或键盘聚焦提示时挂载
function TooltipOverlay() {
  const [current, setCurrent] = useState<ActiveTooltip | null>(active)
  const tipRef = useRef<HTMLDivElement>(null)
  const [pos, setPos] = useState<{ left: number; top: number } | null>(null)

  useEffect(() => {
    const onChange = () => {
      setCurrent(active)
    }
    listeners.add(onChange)
    return () => {
      listeners.delete(onChange)
    }
  }, [])

  useEffect(() => {
    if (!current) return
    const dismiss = () => {
      hideTooltip()
    }
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') hideTooltip()
    }
    window.addEventListener('scroll', dismiss, true)
    window.addEventListener('resize', dismiss)
    window.addEventListener('blur', dismiss)
    document.addEventListener('keydown', onKeyDown)
    return () => {
      window.removeEventListener('scroll', dismiss, true)
      window.removeEventListener('resize', dismiss)
      window.removeEventListener('blur', dismiss)
      document.removeEventListener('keydown', onKeyDown)
    }
  }, [current])

  useLayoutEffect(() => {
    if (!current || !tipRef.current) {
      setPos(null)
      return
    }
    if (!current.target.isConnected) {
      hideTooltip()
      return
    }
    setPos(
      computePosition(
        current.target.getBoundingClientRect(),
        tipRef.current.getBoundingClientRect(),
        current.side,
      ),
    )
  }, [current])

  if (!current) return null
  return createPortal(
    <div
      ref={tipRef}
      role="tooltip"
      style={
        pos
          ? { transform: `translate3d(${String(pos.left)}px, ${String(pos.top)}px, 0)` }
          : { visibility: 'hidden' }
      }
      className="pointer-events-none fixed top-0 left-0 z-popover flex max-w-prose animate-fade-in items-center gap-2 rounded-sm bg-surface px-3 py-2 text-xs text-foreground shadow-popover"
    >
      <span className="break-words">{current.label}</span>
    </div>,
    document.body,
  )
}

// TooltipProvider 挂载全局共用的单个提示浮层，避免列表与表单内为每项创建独立浮层实例
export function TooltipProvider({ children }: { children: ReactNode }) {
  return (
    <>
      {children}
      <TooltipOverlay />
    </>
  )
}

// Tooltip 在悬停与键盘聚焦时显示说明；overflow 为真时只在子元素的文字被截断时显示
export function Tooltip({
  label,
  side = 'bottom',
  overflow = false,
  children,
  ref,
  onPointerEnter,
  onPointerLeave,
  onPointerDown,
  onFocus,
  onBlur,
  ...rest
}: {
  label: ReactNode
  side?: Side
  overflow?: boolean
  children: ReactNode
  ref?: Ref<HTMLElement>
} & HTMLAttributes<HTMLElement>) {
  const triggerRef = useRef<HTMLElement | null>(null)
  const lastNodeRef = useRef<HTMLElement | null>(null)
  useEffect(() => {
    if (active) syncActiveLabel(triggerRef.current, label, side)
  }, [label, side])
  useEffect(
    () => () => {
      if (lastNodeRef.current) hideTooltip(lastNodeRef.current)
    },
    [],
  )

  return (
    <Slot.Slot
      {...rest}
      ref={(node: HTMLElement | null) => {
        if (node === null && lastNodeRef.current) hideTooltip(lastNodeRef.current)
        triggerRef.current = node
        if (node !== null) lastNodeRef.current = node
        if (typeof ref === 'function') ref(node)
        else if (ref) ref.current = node
      }}
      onPointerEnter={(event) => {
        onPointerEnter?.(event)
        showTooltip(event.currentTarget, label, side, overflow)
      }}
      onPointerLeave={(event) => {
        onPointerLeave?.(event)
        hideTooltip(event.currentTarget)
      }}
      onPointerDown={(event) => {
        onPointerDown?.(event)
        hideTooltip(event.currentTarget)
      }}
      onFocus={(event) => {
        onFocus?.(event)
        if (event.currentTarget.matches(':focus-visible')) {
          showTooltip(event.currentTarget, label, side, overflow)
        }
      }}
      onBlur={(event) => {
        onBlur?.(event)
        hideTooltip(event.currentTarget)
      }}
    >
      {children}
    </Slot.Slot>
  )
}

// DisabledHint 在 reason 非空时把子元素包在可悬停的外层中，悬停显示不可用的原因；不可用的按钮自身不响应悬停
export function DisabledHint({ reason, children }: { reason: string; children: ReactNode }) {
  if (!reason) return children
  return (
    <Tooltip label={reason}>
      <span className="inline-flex">{children}</span>
    </Tooltip>
  )
}
