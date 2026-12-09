import { useSyncExternalStore } from 'react'

let dirty = false
let discardHandler: (() => void) | undefined
const listeners = new Set<() => void>()

// setSettingsDirty 更新设置页的未保存状态与放弃修改回调，供侧栏圆点与顶栏退出登录确认使用
export function setSettingsDirty(next: boolean, onDiscard?: () => void) {
  discardHandler = next ? onDiscard : undefined
  if (dirty === next) return
  dirty = next
  for (const listener of listeners) listener()
}

// discardSettings 放弃设置页当前的未保存修改
export function discardSettings() {
  discardHandler?.()
  setSettingsDirty(false)
}

// useSettingsDirty 返回设置页当前是否有未保存改动
export function useSettingsDirty() {
  return useSyncExternalStore(
    (listener) => {
      listeners.add(listener)
      return () => {
        listeners.delete(listener)
      }
    },
    () => dirty,
  )
}
