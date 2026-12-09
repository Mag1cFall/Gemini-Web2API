import { useQueryClient } from '@tanstack/react-query'
import { Boxes } from 'lucide-react'
import { memo, useCallback, useMemo, useRef, useState } from 'react'
import { useSearchParams } from 'react-router'

import { appMessages } from '@/app/messages'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardEmpty, CardHeader, CountBadge, PageHeader } from '@/components/ui/page'
import { SearchInput } from '@/components/ui/search-input'
import { ErrorState, PagePlaceholder } from '@/components/ui/states'
import { Switch } from '@/components/ui/switch'
import { Table, Td, Th } from '@/components/ui/table'
import { toast } from '@/components/ui/toast'
import { Tooltip } from '@/components/ui/tooltip'
import { modelsMessages } from '@/features/models/messages'
import { ModelDetailSheet } from '@/features/models/ModelDetailSheet'
import { modelsKey, useModels } from '@/features/models/queries'
import type { Model } from '@/features/models/types'
import { toggleHiddenModels } from '@/features/models/visibility'
import { configKey, useConfig } from '@/features/settings/queries'
import type { ServiceConfig } from '@/features/settings/types'
import { api } from '@/lib/api'
import { formatNumber } from '@/lib/format'
import { fill, plural, useI18n, useMessages } from '@/lib/i18n'

// ModelsTable 渲染模型目录表，memo 隔离详情弹窗开关时的整表重渲染
const ModelsTable = memo(function ModelsTable({
  rows,
  locked,
  hasConfig,
  pendingIds,
  onSelect,
  onToggle,
}: {
  rows: Model[]
  locked: boolean
  hasConfig: boolean
  pendingIds: ReadonlySet<string>
  onSelect: (id: string) => void
  onToggle: (model: Model, open: boolean) => void
}) {
  const m = useMessages(modelsMessages)
  const { language } = useI18n()
  return (
    <Table label={m.title}>
      <thead>
        <tr>
          <Th>{m.model}</Th>
          <Th className="w-full">{m.capabilities}</Th>
          <Th className="@max-[860px]:hidden">{m.thinking}</Th>
          <Th className="text-right @max-[640px]:hidden">{m.context}</Th>
          <Th>{m.accounts}</Th>
          <Th className="text-right">{m.apiAccess}</Th>
        </tr>
      </thead>
      <tbody>
        {rows.map((model) => {
          const capabilities = model.capabilities.join(' · ') || m.none
          const hidden = Boolean(model.hidden)
          const control = model.alias_of ? (
            <Tooltip label={fill(m.accessFollowsTarget, { target: model.alias_of })}>
              <span className="inline-flex">
                <Badge tone={hidden ? 'neutral' : 'success'}>{hidden ? m.hidden : m.open}</Badge>
              </span>
            </Tooltip>
          ) : (
            <Switch
              aria-label={fill(m.toggleAccess, { model: model.id })}
              checked={!hidden}
              disabled={locked || !hasConfig || pendingIds.has(model.id)}
              onCheckedChange={(open) => {
                onToggle(model, open)
              }}
            />
          )
          return (
            <tr key={model.id} className={hidden ? 'opacity-70 hover:bg-hover' : 'hover:bg-hover'}>
              <Td className="whitespace-nowrap">
                <div className="flex flex-col gap-1">
                  <div className="flex h-6 items-center gap-2">
                    <button
                      type="button"
                      aria-label={fill(m.openDetail, { model: model.id })}
                      onClick={() => {
                        onSelect(model.id)
                      }}
                      className="text-left font-medium text-primary hover:text-primary-hover hover:underline"
                    >
                      {model.display_name || model.id}
                    </button>
                    {model.default && <Badge tone="info">{m.default}</Badge>}
                    {hidden && <Badge tone="neutral">{m.hidden}</Badge>}
                  </div>
                  <span className="font-mono text-xs text-foreground-muted">
                    {model.id}
                    {model.alias_of ? ' · ' + fill(m.alias, { target: model.alias_of }) : ''}
                  </span>
                </div>
              </Td>
              <Td className="max-w-0">
                <Tooltip overflow label={capabilities}>
                  <div className="truncate font-mono text-foreground-muted">{capabilities}</div>
                </Tooltip>
              </Td>
              <Td className="font-mono whitespace-nowrap text-foreground-muted @max-[860px]:hidden">
                {model.thinking_levels.join(' · ') || m.none}
              </Td>
              <Td className="text-right whitespace-nowrap text-foreground-muted @max-[640px]:hidden">
                {formatNumber(model.max_context_window, language)}
              </Td>
              <Td className="whitespace-nowrap">
                <div className="flex flex-nowrap gap-1">
                  <Badge tone="success">
                    {fill(plural(language, model.accounts.length, m.availableOne, m.available), {
                      count: model.accounts.length,
                    })}
                  </Badge>
                  {model.cooling_accounts.length > 0 && (
                    <Badge tone="warning">
                      {fill(m.cooling, { count: model.cooling_accounts.length })}
                    </Badge>
                  )}
                </div>
              </Td>
              <Td className="text-right whitespace-nowrap">
                <div className="flex justify-end">
                  {locked && !model.alias_of ? (
                    <Tooltip label={m.accessLockedEnv}>
                      <span className="inline-flex">{control}</span>
                    </Tooltip>
                  ) : (
                    control
                  )}
                </div>
              </Td>
            </tr>
          )
        })}
      </tbody>
    </Table>
  )
})

// ModelsPage 列出全部模型目录并逐个切换 API 开放状态，点击立即翻转并仅锁当前行顺序写入，失败回滚；搜索词写入地址的 q 参数，点模型名称打开详情
export function ModelsPage() {
  const m = useMessages(modelsMessages)
  const app = useMessages(appMessages)
  const { language } = useI18n()
  const [params, setParams] = useSearchParams()
  const q = params.get('q') ?? ''
  const client = useQueryClient()
  const models = useModels()
  const config = useConfig()
  const [selected, setSelected] = useState<string | null>(null)
  const [pendingIds, setPendingIds] = useState<ReadonlySet<string>>(() => new Set())
  const [overrides, setOverrides] = useState<ReadonlyMap<string, boolean>>(() => new Map())
  const queueRef = useRef<Promise<void>>(Promise.resolve())
  const inFlightRef = useRef(0)

  const toggleModel = useCallback(
    (target: Model, open: boolean) => {
      const hidden = !open
      setOverrides((current) => {
        const next = new Map(current)
        next.set(target.id, hidden)
        return next
      })
      setPendingIds((current) => new Set([...current, target.id]))
      inFlightRef.current += 1
      const run = async () => {
        try {
          const latestConfig = client.getQueryData<ServiceConfig>(configKey)
          const latestModels = client.getQueryData<{ models: Model[] }>(modelsKey)?.models ?? []
          const hidden_models = toggleHiddenModels(
            latestConfig?.hidden_models ?? '',
            target,
            latestModels,
            open,
          )
          const data = await api<ServiceConfig>('/api/config', {
            method: 'PUT',
            json: { hidden_models },
          })
          client.setQueryData(configKey, data)
          toast({
            tone: 'success',
            title: fill(open ? m.accessOpened : m.accessClosed, { model: target.id }),
          })
        } catch (error) {
          setOverrides((current) => {
            if (!current.has(target.id)) return current
            const next = new Map(current)
            next.delete(target.id)
            return next
          })
          toast({
            tone: 'error',
            title: m.saveFailed,
            detail: error instanceof Error ? error.message : String(error),
          })
        } finally {
          setPendingIds((current) => {
            const next = new Set(current)
            next.delete(target.id)
            return next
          })
          inFlightRef.current -= 1
          if (inFlightRef.current === 0) {
            void client.refetchQueries({ queryKey: modelsKey }).finally(() => {
              if (inFlightRef.current === 0) setOverrides(new Map())
            })
          }
        }
      }
      queueRef.current = queueRef.current.then(run, run)
    },
    [client, m.accessClosed, m.accessOpened, m.saveFailed],
  )
  const allModels = models.data?.models
  const catalog = useMemo(() => {
    if (!allModels) return []
    if (overrides.size === 0) return allModels
    return allModels.map((item) => {
      const overridden =
        overrides.get(item.id) ?? (item.alias_of ? overrides.get(item.alias_of) : undefined)
      return overridden === undefined ? item : { ...item, hidden: overridden }
    })
  }, [allModels, overrides])
  const needle = q.trim().toLowerCase()
  const rows = useMemo(
    () =>
      catalog.filter(
        (model) =>
          !needle ||
          model.id.toLowerCase().includes(needle) ||
          model.display_name.toLowerCase().includes(needle),
      ),
    [catalog, needle],
  )
  if (models.isPending) {
    return <PagePlaceholder title={m.title} description={m.description} label={m.title} />
  }
  if (models.isError) {
    return (
      <ErrorState
        title={m.title}
        error={models.error}
        retryLabel={app.retry}
        onRetry={() => void models.refetch()}
      />
    )
  }
  const locked = Boolean(config.data?.locked.HIDDEN_MODELS)
  const openCount = rows.filter((model) => !model.hidden).length
  return (
    <>
      <PageHeader title={m.title} description={m.description} />
      <Card className="@container">
        <CardHeader
          title={m.catalog}
          actions={
            <>
              <CountBadge>
                {fill(m.openCount, {
                  open: formatNumber(openCount, language),
                  total: formatNumber(rows.length, language),
                })}
              </CountBadge>
              <SearchInput
                aria-label={m.search}
                placeholder={m.search}
                value={q}
                onChange={(event) => {
                  const search = new URLSearchParams(params)
                  if (event.target.value) search.set('q', event.target.value)
                  else search.delete('q')
                  setParams(search, { replace: true })
                }}
                className="w-[240px]"
              />
            </>
          }
        />
        {catalog.length === 0 ? (
          <CardEmpty icon={<Boxes size={20} aria-hidden />}>
            <span className="flex flex-col gap-1">
              <span>{m.empty}</span>
              <span className="text-xs">{m.emptyHint}</span>
            </span>
          </CardEmpty>
        ) : rows.length === 0 ? (
          <CardEmpty icon={<Boxes size={20} aria-hidden />}>
            <span className="flex flex-col items-center gap-2">
              <span>{m.noMatch}</span>
              <Button
                size="sm"
                variant="ghost"
                onClick={() => {
                  const search = new URLSearchParams(params)
                  search.delete('q')
                  setParams(search, { replace: true })
                }}
              >
                {m.clearSearch}
              </Button>
            </span>
          </CardEmpty>
        ) : (
          <ModelsTable
            rows={rows}
            locked={locked}
            hasConfig={Boolean(config.data)}
            pendingIds={pendingIds}
            onSelect={setSelected}
            onToggle={toggleModel}
          />
        )}
      </Card>
      <ModelDetailSheet
        model={catalog.find((model) => model.id === selected) ?? null}
        onClose={() => {
          setSelected(null)
        }}
      />
    </>
  )
}
