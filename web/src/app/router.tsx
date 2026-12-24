import { createBrowserRouter, useLocation } from 'react-router'

import { Layout } from '@/app/Layout'
import { NotFound, RouteError } from '@/app/RouteError'
import { routeLoaders } from '@/app/routes'
import { basePath } from '@/lib/api'

// CatchAll 渲染未匹配路径的空状态
function CatchAll() {
  return <NotFound path={useLocation().pathname} />
}

// router 定义全部页面，页面代码按路由拆分加载，路由挂在 basePath 下
export const router = createBrowserRouter(
  [
    {
      path: '/login',
      lazy: routeLoaders['/login'],
      errorElement: <RouteError />,
    },
    {
      element: <Layout />,
      errorElement: <RouteError />,
      children: [
        {
          errorElement: <RouteError />,
          children: [
            { index: true, lazy: routeLoaders['/'] },
            { path: 'connect', lazy: routeLoaders['/connect'] },
            { path: 'logs', lazy: routeLoaders['/logs'] },
            { path: 'requests', lazy: routeLoaders['/requests'] },
            { path: 'usage', lazy: routeLoaders['/usage'] },
            { path: 'accounts', lazy: routeLoaders['/accounts'] },
            { path: 'accounts/import', lazy: routeLoaders['/accounts/import'] },
            { path: 'accounts/:id', lazy: routeLoaders['/accounts/:id'] },
            { path: 'models', lazy: routeLoaders['/models'] },
            { path: 'playground', lazy: routeLoaders['/playground'] },
            { path: 'local-tools', lazy: routeLoaders['/local-tools'] },
            { path: 'settings/:section?', lazy: routeLoaders['/settings'] },
            { path: 'about', lazy: routeLoaders['/about'] },
            { path: '*', Component: CatchAll },
          ],
        },
      ],
    },
  ],
  { basename: basePath },
)
