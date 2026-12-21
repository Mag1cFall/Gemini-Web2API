import {
  Boxes,
  Cable,
  ChartColumn,
  ChevronDown,
  FolderCog,
  LayoutDashboard,
  LoaderCircle,
  type LucideIcon,
  MessageSquare,
  ScrollText,
  Server,
  Settings,
  SquareActivity,
  UserPlus,
  Users,
  Wrench,
} from 'lucide-react'
import { type ReactNode, useEffect, useLayoutEffect, useRef, useState } from 'react'
import { createPortal } from 'react-dom'
import { Navigate, NavLink, Outlet, useLocation } from 'react-router'

import { type EventsConnection, useAdminEvents } from '@/app/events'
import { Header } from '@/app/Header'
import { ListenNotice } from '@/app/ListenNotice'
import { appMessages } from '@/app/messages'
import { lastLocation, useRememberLocation } from '@/app/remember'
import { prefetchRoute } from '@/app/routes'
import { SessionError } from '@/app/SessionError'
import { Collapse } from '@/components/ui/collapse'
import {
  enterModalLayer,
  shouldBackdropDismiss,
  trapTabKey,
  usePresence,
} from '@/components/ui/dialog'
import { CountBadge } from '@/components/ui/page'
import { Loading } from '@/components/ui/states'
import { Tooltip } from '@/components/ui/tooltip'
import { useSession } from '@/features/service/queries'
import { useDirtyPage } from '@/features/settings/dirty'
import { useConfig, useLocalMCP } from '@/features/settings/queries'
import { fill, useMessages } from '@/lib/i18n'
import { useNow } from '@/lib/time'

// prefetchDelayMs 是侧栏悬停或聚焦后预加载页面代码的延迟毫秒数
const prefetchDelayMs = 150

// NavItem 是一个导航目的地，badge 显示在文字右侧
interface NavItem {
  to: string
  label: string
  icon: LucideIcon
  end?: boolean
  badge?: ReactNode
}

// LocalMCPPendingBadge 是侧栏“本机工具”项上待批准写操作的数量，本机工具关闭或没有待批准时不显示
function LocalMCPPendingBadge() {
  const enabled = useConfig().data?.local_mcp_enabled ?? false
  const count = useLocalMCP(enabled).data?.pending.length ?? 0
  return count > 0 ? <CountBadge>{count}</CountBadge> : null
}

// navClass 是导航项的外观：悬停与选中为浅灰圆角底，选中项左缘为 4×16 品牌蓝竖条
const navClass =
  'relative flex h-control items-center gap-3 rounded-sm pr-2 pl-[42px] text-base text-foreground hover:bg-nav-active active:bg-nav-pressed aria-[current=page]:bg-nav-active aria-[current=page]:before:absolute aria-[current=page]:before:top-1/2 aria-[current=page]:before:left-0 aria-[current=page]:before:h-4 aria-[current=page]:before:w-1 aria-[current=page]:before:-translate-y-1/2 aria-[current=page]:before:rounded-full aria-[current=page]:before:bg-primary'

// NavRow 渲染一个导航项，回到该项时恢复上次的查询参数，悬停或聚焦 150 ms 后预加载页面代码，文字截断时悬停显示全文
function NavRow({
  item,
  className = navClass,
  dot = false,
}: {
  item: NavItem
  className?: string
  dot?: boolean
}) {
  const location = useLocation()
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined)
  const schedulePrefetch = () => {
    clearTimeout(timer.current)
    timer.current = setTimeout(() => {
      prefetchRoute(item.to)
    }, prefetchDelayMs)
  }
  const cancelPrefetch = () => {
    clearTimeout(timer.current)
  }
  useEffect(
    () => () => {
      clearTimeout(timer.current)
    },
    [],
  )
  return (
    <NavLink
      to={lastLocation(item.to, item.end ?? false, location)}
      end={item.end ?? false}
      className={className}
      onPointerEnter={schedulePrefetch}
      onPointerLeave={cancelPrefetch}
      onFocus={schedulePrefetch}
      onBlur={cancelPrefetch}
    >
      <item.icon size={20} aria-hidden className="shrink-0" />
      <Tooltip overflow label={item.label} side="right">
        <span className="min-w-0 flex-1 truncate">{item.label}</span>
      </Tooltip>
      {item.badge}
      {dot && <span aria-hidden className="size-2 shrink-0 rounded-full bg-primary" />}
    </NavLink>
  )
}

// collapsedKey 是本地存储中保存已收起分组的键
const collapsedKey = 'gemini-web2api.nav.collapsed'

// readCollapsed 读取已收起的分组，本地存储不可用时全部展开
function readCollapsed(): string[] {
  try {
    const value: unknown = JSON.parse(localStorage.getItem(collapsedKey) ?? '[]')
    return Array.isArray(value) ? value.filter((item) => typeof item === 'string') : []
  } catch {
    return []
  }
}

// NavGroup 是可折叠的一组导航项，分组行左侧为图标，右侧为折叠箭头
function NavGroup({
  id,
  title,
  icon: Icon,
  items,
  collapsed,
  dirtyPage,
  onToggle,
}: {
  id: string
  title: string
  icon: LucideIcon
  items: NavItem[]
  collapsed: boolean
  dirtyPage: string
  onToggle: (id: string) => void
}) {
  return (
    <li className="flex flex-col">
      <button
        type="button"
        aria-expanded={!collapsed}
        aria-controls={'nav-' + id}
        onClick={() => {
          onToggle(id)
        }}
        className="flex h-control items-center gap-2 rounded-sm pr-1 pl-4 text-base text-foreground hover:bg-nav-active active:bg-nav-pressed"
      >
        <Icon size={20} aria-hidden className="shrink-0" />
        <span className="min-w-0 flex-1 truncate text-left">{title}</span>
        <span aria-hidden className="flex size-[28px] items-center justify-center">
          <ChevronDown
            size={16}
            className={
              'text-foreground-muted transition-transform duration-(--duration-base) ' +
              (collapsed ? '-rotate-90' : '')
            }
          />
        </span>
      </button>
      <Collapse open={!collapsed} id={'nav-' + id}>
        <ul className="flex flex-col gap-1 pt-1">
          {items.map((item) => (
            <li key={item.to}>
              <NavRow item={item} dot={dirtyPage === item.to} />
            </li>
          ))}
        </ul>
      </Collapse>
    </li>
  )
}

// OfflineCard 是事件流断开时侧栏顶部的离线卡片，倒计时结束自动重连
function OfflineCard({ connection }: { connection: EventsConnection }) {
  const m = useMessages(appMessages)
  const now = useNow(1000)
  const seconds = Math.max(0, Math.ceil((connection.retryAt - now.getTime()) / 1000))
  const retrying = connection.phase === 'retrying'
  return (
    <div
      role="status"
      className="mx-1 flex flex-col gap-2 rounded-md border border-offline-border bg-offline p-3 text-white"
    >
      <div className="flex flex-col">
        <span className="text-base font-semibold">{m.offlineTitle}</span>
        <span className="text-xs">{m.offlineReason}</span>
      </div>
      <button
        type="button"
        disabled={retrying}
        onClick={connection.reconnect}
        className="flex h-[28px] items-center justify-center gap-1 self-start rounded-sm border border-white px-3 text-xs hover:bg-white/15 disabled:cursor-default"
      >
        {retrying ? (
          <>
            <LoaderCircle size={14} aria-hidden className="animate-spin" />
            {m.reconnecting}
          </>
        ) : (
          fill(m.reconnectIn, { seconds })
        )}
      </button>
    </div>
  )
}

// PageBody 包裹页面主体并同步底部留白：内容在当前视口放得下时不因 pb-8 产生空滚，超出视口时保留 pb-8
function PageBody({ fullWidth, children }: { fullWidth: boolean; children: ReactNode }) {
  const contentRef = useRef<HTMLDivElement>(null)
  useLayoutEffect(() => {
    const content = contentRef.current
    const main = content?.parentElement
    if (!content || !main) return
    let removedPad = false
    const sync = () => {
      const overflow = main.scrollHeight - main.clientHeight
      if (!removedPad) {
        if (overflow <= 0) return
        const pad = Number.parseFloat(getComputedStyle(content).paddingBottom) || 0
        if (pad <= 0 || overflow > pad + 1) return
        content.style.paddingBottom = '0px'
        removedPad = true
      } else if (overflow > 0) {
        content.style.paddingBottom = ''
        removedPad = false
      }
    }
    const resize = new ResizeObserver(sync)
    const observe = () => {
      resize.disconnect()
      resize.observe(main)
      resize.observe(content)
      for (const child of content.children) resize.observe(child)
    }
    observe()
    const mutate = new MutationObserver(() => {
      observe()
      sync()
    })
    mutate.observe(content, { childList: true })
    sync()
    return () => {
      mutate.disconnect()
      resize.disconnect()
    }
  }, [])
  return (
    <div
      ref={contentRef}
      className={
        'flex min-h-full w-full flex-col gap-3 px-10 pt-8 pb-8 max-lg:px-4 max-lg:pt-4 [&>header]:mb-3 ' +
        (fullWidth ? '' : 'mx-auto max-w-page')
      }
    >
      {children}
    </div>
  )
}

// MobileNavDrawer 是窄屏左侧导航抽屉，打开时锁定焦点并支持遮罩点击与 Esc 关闭，不改写 body 样式避免全页样式重算
function MobileNavDrawer({
  open,
  label,
  onClose,
  children,
}: {
  open: boolean
  label: string
  onClose: () => void
  children: ReactNode
}) {
  const mounted = usePresence(open)
  const panelRef = useRef<HTMLDivElement>(null)
  const onCloseRef = useRef(onClose)
  useEffect(() => {
    onCloseRef.current = onClose
  }, [onClose])
  useEffect(() => {
    if (!open) return
    const layer = enterModalLayer()
    const previousFocus =
      document.activeElement instanceof HTMLElement ? document.activeElement : null
    panelRef.current?.focus({ preventScroll: true })
    const onKeyDown = (event: KeyboardEvent) => {
      if (!layer.isTop()) return
      if (event.key === 'Escape') {
        if (event.defaultPrevented || event.isComposing) return
        event.preventDefault()
        onCloseRef.current()
        return
      }
      if (panelRef.current) trapTabKey(panelRef.current, event)
    }
    document.addEventListener('keydown', onKeyDown)
    return () => {
      document.removeEventListener('keydown', onKeyDown)
      layer.leave()
      if (previousFocus?.isConnected) previousFocus.focus({ preventScroll: true })
    }
  }, [open])
  if (!mounted) return null
  const state = open ? 'open' : 'closed'
  return createPortal(
    <div
      data-state={state}
      className="fixed inset-0 z-modal data-[state=closed]:pointer-events-none lg:hidden"
    >
      <div
        aria-hidden
        data-state={state}
        onPointerDown={(event) => {
          if (shouldBackdropDismiss(event)) onClose()
        }}
        className="absolute inset-0 bg-overlay data-[state=closed]:pointer-events-none data-[state=closed]:animate-fade-out data-[state=open]:animate-fade-in"
      />
      <div
        ref={panelRef}
        role="dialog"
        aria-modal="true"
        aria-label={label}
        data-state={state}
        tabIndex={-1}
        className="relative flex h-full w-sidebar max-w-[85vw] flex-col bg-background pt-2 shadow-modal focus:outline-none data-[state=closed]:pointer-events-none data-[state=closed]:animate-drawer-out data-[state=open]:animate-drawer-in"
      >
        {children}
      </div>
    </div>,
    document.body,
  )
}

// Layout 是登录后的外壳：标题栏、左列分组导航与内容面板
export function Layout() {
  const m = useMessages(appMessages)
  const location = useLocation()
  const [drawer, setDrawer] = useState<string | null>(null)
  const session = useSession()
  const authenticated = session.data?.authenticated === true
  const connection = useAdminEvents(authenticated)
  const [collapsed, setCollapsed] = useState(readCollapsed)
  const dirtyPage = useDirtyPage()
  useRememberLocation()
  useEffect(() => {
    if (drawer === null) return
    const media = window.matchMedia('(min-width: 1024px)')
    const closeOnWide = () => {
      if (media.matches) setDrawer(null)
    }
    closeOnWide()
    media.addEventListener('change', closeOnWide)
    return () => {
      media.removeEventListener('change', closeOnWide)
    }
  }, [drawer])
  if (session.isPending) return <Loading label={m.loading} />
  if (session.isError && !session.data) {
    return <SessionError error={session.error} onRetry={() => void session.refetch()} />
  }
  if (!authenticated) {
    return (
      <Navigate
        to={'/login?next=' + encodeURIComponent(location.pathname + location.search)}
        replace
      />
    )
  }
  const toggle = (id: string) => {
    const next = collapsed.includes(id)
      ? collapsed.filter((item) => item !== id)
      : [...collapsed, id]
    setCollapsed(next)
    try {
      localStorage.setItem(collapsedKey, JSON.stringify(next))
    } catch {
      // 本地存储不可用时只在本次会话生效
    }
  }
  const groups: { id: string; title: string; icon: LucideIcon; items: NavItem[] }[] = [
    {
      id: 'service',
      title: m.groupService,
      icon: Server,
      items: [
        { to: '/', label: m.overview, icon: LayoutDashboard, end: true },
        { to: '/connect', label: m.connect, icon: Cable },
        { to: '/logs', label: m.logs, icon: ScrollText },
        { to: '/requests', label: m.requests, icon: SquareActivity },
        { to: '/usage', label: m.usage, icon: ChartColumn },
      ],
    },
    {
      id: 'accounts',
      title: m.groupAccounts,
      icon: Users,
      items: [
        { to: '/accounts', label: m.accounts, icon: Users, end: true },
        { to: '/accounts/import', label: m.importAccount, icon: UserPlus },
      ],
    },
    {
      id: 'tools',
      title: m.groupTools,
      icon: Wrench,
      items: [
        { to: '/models', label: m.models, icon: Boxes },
        { to: '/playground', label: m.playground, icon: MessageSquare },
        {
          to: '/local-tools',
          label: m.localTools,
          icon: FolderCog,
          badge: <LocalMCPPendingBadge />,
        },
      ],
    },
  ]
  const offline = connection.phase === 'waiting' || connection.phase === 'retrying'
  const sidebar = (
    <>
      {offline && <OfflineCard connection={connection} />}
      <nav
        aria-label={m.navLabel}
        className="flex min-h-0 flex-1 flex-col overflow-y-auto px-1 pt-2 pb-2"
      >
        <ul className="flex flex-col gap-1">
          {groups.map((group) => (
            <NavGroup
              key={group.id}
              {...group}
              collapsed={collapsed.includes(group.id)}
              dirtyPage={dirtyPage}
              onToggle={toggle}
            />
          ))}
        </ul>
      </nav>
      <div className="border-t-2 border-nav-active px-1 py-2">
        <NavRow
          item={{ to: '/settings', label: m.settings, icon: Settings }}
          dot={dirtyPage === '/settings'}
          className={navClass.replace('pl-[42px]', 'pl-4').replace('gap-3', 'gap-2')}
        />
      </div>
    </>
  )
  return (
    <div className="flex h-dvh flex-col overflow-hidden bg-background safe-x">
      <a
        href="#main"
        className="sr-only z-toast rounded-md bg-surface px-4 py-2 focus:not-sr-only focus:fixed focus:top-2 focus:left-2"
      >
        {m.skipToContent}
      </a>
      <Header
        onMenu={() => {
          setDrawer(location.pathname)
        }}
      />
      <MobileNavDrawer
        open={drawer === location.pathname}
        label={m.navLabel}
        onClose={() => {
          setDrawer(null)
        }}
      >
        {sidebar}
      </MobileNavDrawer>
      <div className="flex min-h-0 flex-1">
        <aside className="hidden w-sidebar shrink-0 flex-col lg:flex">{sidebar}</aside>
        <main
          id="main"
          tabIndex={-1}
          className="relative min-w-0 flex-1 [scrollbar-gutter:stable_both-edges] overflow-y-auto rounded-tl-panel border-t border-l border-panel-edge bg-panel focus:outline-none"
        >
          <ListenNotice />
          {offline && (
            <p
              role="status"
              className="sticky top-0 z-sticky bg-warning-soft px-6 py-2 text-sm text-warning-text lg:hidden"
            >
              {m.offlineReason}
            </p>
          )}
          <PageBody fullWidth={location.pathname === '/logs'}>
            <Outlet />
          </PageBody>
        </main>
      </div>
    </div>
  )
}
