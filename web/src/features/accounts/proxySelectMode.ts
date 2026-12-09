export const modePool = '__pool__'
export const modeDirect = '__direct__'
export const modeCustom = '__custom__'

// resolveProxySelectMode 根据当前代理值、已加载的代理池标识与是否手动展开自定义框决定下拉选中项
export function resolveProxySelectMode(
  value: string,
  poolIDs: readonly string[],
  customOpen: boolean,
): string {
  if (customOpen) return modeCustom
  if (value === '') return modePool
  if (value === 'direct') return modeDirect
  if (poolIDs.includes(value)) return value
  return modeCustom
}
