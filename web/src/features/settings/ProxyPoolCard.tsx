import { useMutation, useQueryClient } from '@tanstack/react-query'

import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardHeader } from '@/components/ui/page'
import { Table, Td, Th } from '@/components/ui/table'
import { toast } from '@/components/ui/toast'
import { Tooltip } from '@/components/ui/tooltip'
import { settingsMessages } from '@/features/settings/messages'
import { proxiesKey, useProxies } from '@/features/settings/queries'
import type { ProxyStatus } from '@/features/settings/types'
import { api } from '@/lib/api'
import { serverText, useMessages } from '@/lib/i18n'

// ProxyPoolCard 列出代理池中每个代理的检测结果、延迟、出口 IP 与绑定的账号，支持全部检测与单条测活，代理池为空时不显示
export function ProxyPoolCard() {
  const m = useMessages(settingsMessages)
  const client = useQueryClient()
  const proxies = useProxies()
  const checkAll = useMutation({
    mutationFn: () => api<{ proxies: ProxyStatus[] }>('/api/proxies/check', { method: 'POST' }),
    onSuccess: (data) => {
      client.setQueryData(proxiesKey, data)
    },
    onError: (error) => {
      toast({ tone: 'error', title: m.poolCheckFailed, detail: error.message })
    },
  })
  const checkOne = useMutation({
    mutationFn: (id: string) =>
      api<{ proxy: ProxyStatus; proxies: ProxyStatus[] }>('/api/proxies/check', {
        method: 'POST',
        json: { id },
      }),
    onSuccess: (data) => {
      client.setQueryData(proxiesKey, { proxies: data.proxies })
    },
    onError: (error) => {
      toast({ tone: 'error', title: m.poolCheckFailed, detail: error.message })
    },
  })
  const checkingID = checkOne.isPending ? checkOne.variables : null
  if (!proxies.data?.length) return null
  return (
    <Card>
      <CardHeader
        title={m.poolTitle}
        description={m.poolDescription}
        actions={
          <Button
            loading={checkAll.isPending}
            disabled={checkOne.isPending}
            onClick={() => {
              checkAll.mutate()
            }}
          >
            {m.poolCheck}
          </Button>
        }
      />
      <Table label={m.poolTitle}>
        <thead>
          <tr>
            <Th>{m.poolProxy}</Th>
            <Th>{m.poolState}</Th>
            <Th>{m.poolLatency}</Th>
            <Th>{m.poolExitIP}</Th>
            <Th>{m.poolAccounts}</Th>
            <Th className="text-right">{m.poolActions}</Th>
          </tr>
        </thead>
        <tbody>
          {proxies.data.map((proxy) => (
            <tr key={proxy.id}>
              <Td>
                <div className="font-mono whitespace-nowrap">{proxy.url}</div>
                {proxy.error && (
                  <Tooltip overflow label={serverText(proxy.error)}>
                    <div className="max-w-cell truncate text-xs text-error-text">
                      {serverText(proxy.error)}
                    </div>
                  </Tooltip>
                )}
              </Td>
              <Td>
                {!proxy.checked_at ? (
                  <Badge tone="neutral">{m.poolUnchecked}</Badge>
                ) : proxy.healthy ? (
                  <Badge tone="success">{m.poolHealthy}</Badge>
                ) : (
                  <Badge tone="error">{m.poolUnhealthy}</Badge>
                )}
              </Td>
              <Td className="whitespace-nowrap text-foreground-muted">
                {proxy.checked_at && proxy.healthy ? String(proxy.latency_ms) + ' ms' : '—'}
              </Td>
              <Td className="font-mono whitespace-nowrap text-foreground-muted">
                {proxy.checked_at && proxy.healthy && proxy.exit_ip ? proxy.exit_ip : '—'}
              </Td>
              <Td className="text-foreground-muted">
                {proxy.accounts.length ? proxy.accounts.join(', ') : '—'}
              </Td>
              <Td className="text-right whitespace-nowrap">
                <Button
                  size="sm"
                  variant="secondary"
                  loading={checkingID === proxy.id}
                  disabled={checkAll.isPending || (checkOne.isPending && checkingID !== proxy.id)}
                  onClick={() => {
                    checkOne.mutate(proxy.id)
                  }}
                >
                  {m.poolCheckOne}
                </Button>
              </Td>
            </tr>
          ))}
        </tbody>
      </Table>
    </Card>
  )
}
