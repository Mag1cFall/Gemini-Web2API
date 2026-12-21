import { useSyncExternalStore } from 'react'

let dirtyPage = ''
let discardHandler: (() => void) | undefined
const listeners = new Set<() => void>()

// setSettingsDirty 更新配置类页面的未保存状态与放弃修改回调，page 为该页面的导航路径，供侧栏圆点与顶栏退出登录确认使用
export function setSettingsDirty(page: string, next: boolean, onDiscard?: () => void) {
  discardHandler = next ? onDiscard : undefined
  const value = next ? page : ''
  if (dirtyPage === value) return
  dirtyPage = value
  for (const listener of listeners) listener()
}

// discardSettings 放弃当前页面的未保存修改
export function discardSettings() {
  discardHandler?.()
  setSettingsDirty('', false)
}

// useDirtyPage 返回有未保存改动的页面导航路径，没有时为空
export function useDirtyPage() {
  return useSyncExternalStore(
    (listener) => {
      listeners.add(listener)
      return () => {
        listeners.delete(listener)
      }
    },
    () => dirtyPage,
  )
}
