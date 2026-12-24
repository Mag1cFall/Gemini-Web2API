import { useQuery } from '@tanstack/react-query'

import type { LocalMCPStatus, ProxyStatus, ServiceConfig } from '@/features/settings/types'
import { api } from '@/lib/api'

// configKey 是服务配置的查询键
export const configKey = ['config'] as const

// useConfig 读取 .env 中的服务配置
export function useConfig() {
  return useQuery({ queryKey: configKey, queryFn: () => api<ServiceConfig>('/api/config') })
}

// proxiesKey 是代理池状态的查询键
export const proxiesKey = ['proxies'] as const

// useProxies 读取代理池中每个代理的检测结果与绑定的账号
export function useProxies() {
  return useQuery({
    queryKey: proxiesKey,
    queryFn: () => api<{ proxies: ProxyStatus[] }>('/api/proxies'),
    select: (data) => data.proxies,
    refetchInterval: 5000,
  })
}

// localMCPKey 是本机工具状态的查询键
export const localMCPKey = ['local-mcp'] as const

// useLocalMCP 在已保存的配置启用本机工具时轮询公网入口、账号登记结果、待批准操作与最近调用，关闭时不查询
export function useLocalMCP(enabled: boolean) {
  return useQuery({
    queryKey: localMCPKey,
    queryFn: () => api<LocalMCPStatus>('/api/local-mcp'),
    enabled,
    refetchInterval: 3000,
  })
}
