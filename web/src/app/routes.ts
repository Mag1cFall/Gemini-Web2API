import type { ComponentType } from 'react'

// LazyRoute 是 react-router 路由与侧栏预加载共用的页面懒加载函数
export type LazyRoute = () => Promise<{ Component: ComponentType }>

// routeLoaders 是全部按路由拆分的页面加载表，router 与侧栏悬停预加载共用同一份映射
export const routeLoaders = {
  '/login': async () => ({ Component: (await import('@/features/login/LoginPage')).LoginPage }),
  '/': async () => ({
    Component: (await import('@/features/dashboard/DashboardPage')).DashboardPage,
  }),
  '/connect': async () => ({
    Component: (await import('@/features/connect/ConnectPage')).ConnectPage,
  }),
  '/logs': async () => ({ Component: (await import('@/features/logs/LogsPage')).LogsPage }),
  '/requests': async () => ({
    Component: (await import('@/features/requests/RequestsPage')).RequestsPage,
  }),
  '/usage': async () => ({ Component: (await import('@/features/usage/UsagePage')).UsagePage }),
  '/accounts': async () => ({
    Component: (await import('@/features/accounts/AccountsPage')).AccountsPage,
  }),
  '/accounts/import': async () => ({
    Component: (await import('@/features/accounts/ImportPage')).ImportPage,
  }),
  '/accounts/:id': async () => ({
    Component: (await import('@/features/accounts/AccountPage')).AccountPage,
  }),
  '/models': async () => ({ Component: (await import('@/features/models/ModelsPage')).ModelsPage }),
  '/playground': async () => ({
    Component: (await import('@/features/playground/PlaygroundPage')).PlaygroundPage,
  }),
  '/local-tools': async () => ({
    Component: (await import('@/features/localmcp/LocalMCPPage')).LocalMCPPage,
  }),
  '/settings': async () => ({
    Component: (await import('@/features/settings/SettingsPage')).SettingsPage,
  }),
  '/about': async () => ({ Component: (await import('@/features/about/AboutPage')).AboutPage }),
} satisfies Record<string, LazyRoute>

// prefetched 记录已预加载的路由路径，避免重复触发
const prefetched = new Set<string>()

// prefetchRoute 预加载指定路径对应的页面代码，失败时允许下次重试
export function prefetchRoute(to: string) {
  if (prefetched.has(to) || !(to in routeLoaders)) return
  prefetched.add(to)
  const loader = routeLoaders[to as keyof typeof routeLoaders]
  void loader().catch(() => {
    prefetched.delete(to)
  })
}
