import { splitPairs } from '@/features/settings/validate'

// firstApiKey 返回以逗号分隔的 PROXY_API_KEY 中的第一个 key，未设置时为空串
export function firstApiKey(value: string): string {
  return splitApiKeys(value)[0] ?? ''
}

// splitApiKeys 返回逗号分隔的 PROXY_API_KEY 中去掉首尾空白的各个非空 key
export function splitApiKeys(value: string): string[] {
  return value
    .split(',')
    .map((key) => key.trim())
    .filter(Boolean)
}

// maskKey 返回显示用的 API key：圆点加末 4 位，不足 8 个字符的 key 只取后一半
export function maskKey(key: string) {
  const chars = Array.from(key)
  const tail = Math.min(4, Math.floor(chars.length / 2))
  return '••••' + (tail > 0 ? chars.slice(-tail).join('') : '')
}

// parseAccountBindings 解析 API_KEY_ACCOUNTS 与 MODEL_ACCOUNTS 的 名称:账号|账号 写法，返回各名称绑定的账号
export function parseAccountBindings(value: string) {
  return new Map(splitPairs(value).map(([name, ids]) => [name, ids.split('|')] as const))
}

// formatAccountBindings 把各名称绑定的账号写成 .env 的 名称:账号|账号 写法，按名称排序，没有账号的名称不写
export function formatAccountBindings(bindings: Map<string, readonly string[]>) {
  return [...bindings]
    .filter(([, ids]) => ids.length > 0)
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([name, ids]) => name + ':' + ids.join('|'))
    .join(',')
}

// modelsForKey 返回 key 能请求的模型：绑定了账号的 key 只保留这些账号提供的模型，未绑定的 key 保留全部
export function modelsForKey<T extends { accounts: string[] }>(
  models: T[],
  bound: readonly string[] | undefined,
) {
  return bound ? models.filter((model) => model.accounts.some((id) => bound.includes(id))) : models
}
