import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  ArrowLeft,
  Boxes,
  ChevronRight,
  Globe,
  LogIn,
  MoreHorizontal,
  Power,
  RefreshCw,
  ShieldCheck,
} from 'lucide-react'
import { useEffect, useMemo, useRef, useState } from 'react'
import { Link, useLocation, useNavigate, useParams } from 'react-router'

import { appMessages } from '@/app/messages'
import { Badge, Tag } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Callout } from '@/components/ui/callout'
import { ClampText } from '@/components/ui/clamp'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { Meter } from '@/components/ui/meter'
import { Card, CardEmpty, CardHeader, CountBadge, PageHeader } from '@/components/ui/page'
import { SearchInput } from '@/components/ui/search-input'
import { EmptyState, PagePlaceholder } from '@/components/ui/states'
import { toast } from '@/components/ui/toast'
import { Tooltip } from '@/components/ui/tooltip'
import { abuseText } from '@/features/accounts/AbuseBadge'
import { BrowserLogin } from '@/features/accounts/BrowserLogin'
import { browserLogin, browserLoginKey, sessionOwner } from '@/features/accounts/browserLoginApi'
import { tierLabel } from '@/features/accounts/list'
import {
  accountsMessages,
  accountStateMessages,
  cooldownReason,
  cooldownReasonMessages,
} from '@/features/accounts/messages'
import { ProxyDialog } from '@/features/accounts/ProxyDialog'
import { ProxyValue } from '@/features/accounts/ProxyValue'
import {
  accountsKey,
  runAccountAction,
  useAccounts,
  useClearCooldown,
  useDeleteAccounts,
} from '@/features/accounts/queries'
import type { UsageWindow } from '@/features/accounts/types'
import { stateTone, windowTone } from '@/features/accounts/usage'
import { ModelDetailSheet } from '@/features/models/ModelDetailSheet'
import { useModels } from '@/features/models/queries'
import type { Model } from '@/features/models/types'
import { api } from '@/lib/api'
import { formatDateTime, formatNumber, formatPercent } from '@/lib/format'
import { fill, serverText, useI18n, useMessages } from '@/lib/i18n'
import { useElapsed, useNow } from '@/lib/time'

// AccountPage 是账号详情：状态胶囊、用量窗口与模型冷却
export function AccountPage() {
  const m = useMessages(accountsMessages)
  const app = useMessages(appMessages)
  const sm = useMessages(accountStateMessages)
  const rm = useMessages(cooldownReasonMessages)
  const { language } = useI18n()
  const now = useNow(30_000)
  const { id = '' } = useParams()
  const client = useQueryClient()
  const accounts = useAccounts()
  const modelsQuery = useModels()
  const [proxyOpen, setProxyOpen] = useState(false)
  const [modelSearch, setModelSearch] = useState('')
  const [selectedModelId, setSelectedModelId] = useState<string | null>(null)
  const [reloginOpenId, setReloginOpenId] = useState<string | null>(null)
  const [reloginScroll, setReloginScroll] = useState(0)
  const reloginRef = useRef<HTMLDivElement>(null)
  const clearCooldown = useClearCooldown()
  const remove = useDeleteAccounts()
  const location = useLocation()
  const navigate = useNavigate()
  const verify = useMutation({
    mutationFn: () => runAccountAction(id, { kind: 'verify' }),
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: accountsKey })
      toast({ tone: 'success', title: m.verified })
    },
    onError: (error) => {
      toast({
        tone: 'error',
        title: fill(app.actionFailed, { action: m.verify }),
        detail: error.message,
      })
    },
  })
  const toggle = useMutation({
    mutationFn: (enabled: boolean) => runAccountAction(id, { kind: 'enabled', enabled }),
    onSuccess: () => void client.invalidateQueries({ queryKey: accountsKey }),
    onError: (error, enabled) => {
      toast({
        tone: 'error',
        title: fill(app.actionFailed, { action: enabled ? m.enable : m.disable }),
        detail: error.message,
      })
    },
  })
  const saveProxy = useMutation({
    mutationFn: ({ proxy, current }: { proxy: string; current: string }) =>
      runAccountAction(id, { kind: 'proxy', proxy, current }),
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: accountsKey })
      setProxyOpen(false)
    },
    onError: (error) => {
      toast({
        tone: 'error',
        title: fill(app.actionFailed, { action: m.editProxy }),
        detail: error.message,
      })
    },
  })
  const refreshUsage = useMutation({
    mutationFn: () => api('/api/accounts/' + encodeURIComponent(id) + '/usage', { method: 'POST' }),
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: accountsKey })
      toast({ tone: 'success', title: m.usageRefreshed })
    },
    onError: (error) => {
      toast({
        tone: 'error',
        title: fill(app.actionFailed, { action: m.refreshUsage }),
        detail: error.message,
      })
    },
  })
  const verifyElapsed = useElapsed(verify.isPending)
  const usageElapsed = useElapsed(refreshUsage.isPending)
  const catalogById = useMemo(
    () => new Map((modelsQuery.data?.models ?? []).map((item) => [item.id, item])),
    [modelsQuery.data?.models],
  )
  const account = accounts.data?.accounts.find((item) => item.account_id === id)
  const isBrowser = account?.source === 'browser'
  const needsRelogin =
    isBrowser && (account.state === 'auth_required' || account.state === 'unavailable')
  const loginAvailability = useQuery({
    queryKey: browserLoginKey,
    queryFn: browserLogin.availability,
    enabled: isBrowser,
    gcTime: 0,
    refetchOnMount: 'always',
    retry: false,
  })
  const hasActiveRelogin =
    isBrowser && sessionOwner(loginAvailability.data?.active, account.account_id) === 'match'
  const reloginHash = location.hash === '#relogin'
  const reloginVisible =
    isBrowser &&
    (needsRelogin || reloginHash || reloginOpenId === account.account_id || hasActiveRelogin)
  useEffect(() => {
    if (!reloginVisible) return
    if (!reloginHash && reloginScroll === 0) return
    reloginRef.current?.scrollIntoView({ behavior: 'smooth', block: 'start' })
  }, [reloginVisible, reloginHash, reloginScroll, id])
  if (accounts.isPending) return <PagePlaceholder title={id} label={m.title} />
  if (!account) {
    return (
      <EmptyState
        icon={<ShieldCheck size={20} aria-hidden />}
        title={m.notFound}
        action={
          <Button asChild>
            <Link to="/accounts">{m.back}</Link>
          </Button>
        }
      />
    )
  }
  const usage = account.usage
  const windows = [
    { key: 'current', label: m.window5h, window: usage?.current },
    { key: 'weekly', label: m.windowWeekly, window: usage?.weekly },
  ].filter((item): item is { key: string; label: string; window: UsageWindow } => !!item.window)
  const cooldownFor = (model: string) =>
    account.model_cooldowns?.find((item) => item.model === model && new Date(item.until) > now)
  const modelNeedle = modelSearch.trim().toLowerCase()
  const modelEntries = account.models.map((modelId) => {
    const info = catalogById.get(modelId)
    const group: 'chat' | 'tools' | 'gems' = info?.tool
      ? 'tools'
      : info?.predefined_gem === true || modelId.startsWith('gem-')
        ? 'gems'
        : 'chat'
    return {
      id: modelId,
      name: info !== undefined && info.display_name !== '' ? info.display_name : modelId,
      info,
      group,
    }
  })
  const filteredModels = modelEntries.filter(
    (entry) =>
      !modelNeedle ||
      entry.id.toLowerCase().includes(modelNeedle) ||
      entry.name.toLowerCase().includes(modelNeedle),
  )
  const groupLabels: Record<'chat' | 'tools' | 'gems', string> = {
    chat: m.modelGroupChat,
    tools: m.modelGroupTools,
    gems: m.modelGroupGems,
  }
  const modelGroups = (['chat', 'tools', 'gems'] as const)
    .map((key) => ({
      key,
      label: groupLabels[key],
      items: filteredModels.filter((entry) => entry.group === key),
    }))
    .filter((group) => group.items.length > 0)
  const selectedModel: Model | null = selectedModelId
    ? (catalogById.get(selectedModelId) ?? {
        id: selectedModelId,
        display_name: selectedModelId,
        default: false,
        capabilities: [],
        thinking_levels: [],
        min_context_window: account.context_window ?? 0,
        max_context_window: account.context_window ?? 0,
        accounts: [account.account_id],
        cooling_accounts: cooldownFor(selectedModelId) ? [account.account_id] : [],
      })
    : null
  return (
    <>
      <PageHeader
        back={
          <Link
            to="/accounts"
            className="mb-2 inline-flex items-center gap-1 text-sm text-foreground-muted hover:text-foreground"
          >
            <ArrowLeft size={16} aria-hidden />
            {m.back}
          </Link>
        }
        title={
          <span className="flex flex-wrap items-center gap-3">
            <Badge tone={stateTone(account.state)}>{sm[account.state]}</Badge>
            {account.abuse?.restricted && <Badge tone="warning">{m.abuseFlag}</Badge>}
            <span className="break-all">{account.email ?? account.account_id}</span>
          </span>
        }
        description={[
          account.source === 'browser'
            ? m.sourceBrowser
            : account.source === 'chrome'
              ? m.sourceChrome
              : m.sourceCookie,
          account.profile,
          account.tier && tierLabel(account.tier, m.tierFree),
        ]
          .filter(Boolean)
          .join(' · ')}
        actions={
          <>
            {isBrowser && (
              <Tooltip label={m.reloginHint}>
                <Button
                  variant={needsRelogin ? 'primary' : 'secondary'}
                  size="sm"
                  onClick={() => {
                    setReloginOpenId(account.account_id)
                    setReloginScroll((count) => count + 1)
                  }}
                >
                  <LogIn size={16} aria-hidden />
                  {m.relogin}
                </Button>
              </Tooltip>
            )}
            <Tooltip label={m.verifyHint}>
              <Button
                variant="secondary"
                size="sm"
                onClick={() => {
                  verify.mutate()
                }}
                loading={verify.isPending}
              >
                <ShieldCheck size={16} aria-hidden />
                {m.verify}
              </Button>
            </Tooltip>
            {verifyElapsed >= 1 && (
              <span role="status" className="text-xs text-foreground-muted tabular-nums">
                {verifyElapsed}s
              </span>
            )}
            <Button
              variant="secondary"
              size="sm"
              onClick={() => {
                refreshUsage.mutate()
              }}
              loading={refreshUsage.isPending}
            >
              <RefreshCw size={16} aria-hidden />
              {m.refreshUsage}
            </Button>
            {usageElapsed >= 1 && (
              <span role="status" className="text-xs text-foreground-muted tabular-nums">
                {usageElapsed}s
              </span>
            )}
            <Button
              variant="secondary"
              size="sm"
              onClick={() => {
                setProxyOpen(true)
              }}
            >
              <Globe size={16} aria-hidden />
              {m.editProxy}
            </Button>
            <Button
              variant="secondary"
              size="sm"
              loading={toggle.isPending}
              onClick={() => {
                toggle.mutate(!account.enabled)
              }}
            >
              <Power size={16} aria-hidden />
              {account.enabled ? m.disable : m.enable}
            </Button>
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button variant="secondary" size="icon" aria-label={m.more}>
                  <MoreHorizontal size={18} aria-hidden />
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent>
                <DropdownMenuItem
                  destructive
                  onSelect={() => {
                    remove([account])
                    void navigate('/accounts')
                  }}
                >
                  {m.delete}
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          </>
        }
      />
      {account.abuse?.restricted && (
        <Callout tone="warning" role="status">
          {abuseText(m, account.abuse)}
        </Callout>
      )}

      {account.cooldown_until && new Date(account.cooldown_until) > now && (
        <div className="flex flex-wrap items-center justify-between gap-3 rounded-md bg-warning-soft px-4 py-3 text-sm text-warning-text">
          <p>
            {fill(m.accountCooldown, {
              time: formatDateTime(new Date(account.cooldown_until), now, language),
              reason: cooldownReason(rm, account.cooldown_reason ?? ''),
            })}
          </p>
          <Button
            size="sm"
            loading={clearCooldown.isPending && clearCooldown.variables.scope === '*'}
            onClick={() => {
              clearCooldown.mutate({ account: account.account_id, scope: '*' })
            }}
          >
            {m.clearCooldown}
          </Button>
        </div>
      )}

      {reloginVisible && (
        <div id="relogin" ref={reloginRef} className="scroll-mt-4">
          <BrowserLogin
            key={account.account_id}
            account={account}
            onSuccess={() => {
              setReloginOpenId(null)
              if (reloginHash) {
                void navigate('/accounts/' + encodeURIComponent(account.account_id), {
                  replace: true,
                })
              }
            }}
            {...(!needsRelogin && !hasActiveRelogin
              ? {
                  onClose: () => {
                    setReloginOpenId(null)
                    if (reloginHash) {
                      void navigate('/accounts/' + encodeURIComponent(account.account_id), {
                        replace: true,
                      })
                    }
                  },
                }
              : {})}
          />
        </div>
      )}

      <Card>
        <CardHeader
          title={m.usageWindows}
          actions={
            usage && (
              <span className="text-xs text-foreground-muted">
                {fill(m.fetchedAt, {
                  time: formatDateTime(new Date(usage.fetched_at), now, language),
                })}
              </span>
            )
          }
        />
        <div className="flex flex-col gap-4 px-5 py-5">
          {windows.length === 0 ? (
            <p className="text-sm text-foreground-muted">{m.noUsage}</p>
          ) : (
            <ul className="grid gap-6 sm:grid-cols-2">
              {windows.map(({ key, label, window }) => (
                <li key={key} className="flex flex-col gap-2">
                  <div className="flex items-center justify-between gap-2">
                    <span className="text-base font-medium">{label}</span>
                    <span className="text-xs text-foreground-muted">
                      {fill(m.usedPercent, { percent: formatPercent(window.used_ratio, language) })}
                      {window.remaining !== undefined &&
                        ' · ' +
                          fill(m.remainingPoints, {
                            count: formatNumber(window.remaining, language),
                          })}
                    </span>
                  </div>
                  <Meter
                    value={window.used_ratio}
                    tone={windowTone(window.used_ratio)}
                    label={label}
                  />
                  <span className="text-xs text-foreground-muted">
                    {fill(m.resetAt, {
                      time: formatDateTime(new Date(window.reset_at), now, language),
                    })}
                  </span>
                </li>
              ))}
            </ul>
          )}
          {usage && (usage.remaining_credits !== undefined || usage.use_overage_ai_credits) && (
            <div className="flex flex-wrap gap-2">
              {usage.remaining_credits !== undefined && (
                <Tag>{m.credits + ' ' + formatNumber(usage.remaining_credits, language)}</Tag>
              )}
              {usage.use_overage_ai_credits && <Tag>{m.overage}</Tag>}
            </div>
          )}
        </div>
      </Card>

      <Card>
        <CardHeader
          title={m.modelList}
          actions={
            account.models.length > 0 && (
              <>
                <CountBadge>
                  {modelNeedle
                    ? `${formatNumber(filteredModels.length, language)} / ${formatNumber(account.models.length, language)}`
                    : formatNumber(account.models.length, language)}
                </CountBadge>
                <SearchInput
                  aria-label={m.searchModels}
                  placeholder={m.searchModels}
                  value={modelSearch}
                  onChange={(event) => {
                    setModelSearch(event.target.value)
                  }}
                  className="w-[220px]"
                />
              </>
            )
          }
        />
        {account.models.length === 0 ? (
          <CardEmpty icon={<Boxes size={20} aria-hidden />}>{m.none}</CardEmpty>
        ) : filteredModels.length === 0 ? (
          <CardEmpty icon={<Boxes size={20} aria-hidden />}>
            <span className="flex flex-col items-center gap-2">
              <span>{m.modelsNoMatch}</span>
              <Button
                size="sm"
                variant="ghost"
                onClick={() => {
                  setModelSearch('')
                }}
              >
                {m.clearFilters}
              </Button>
            </span>
          </CardEmpty>
        ) : (
          <div className="max-h-[420px] [scrollbar-gutter:stable] overflow-y-auto">
            {modelGroups.map((group) => (
              <section key={group.key} aria-label={group.label}>
                {modelGroups.length > 1 && (
                  <h3 className="sticky top-0 z-10 flex items-center justify-between border-y border-border bg-panel px-5 py-2 text-xs font-medium text-foreground-muted first:border-t-0">
                    <span>{group.label}</span>
                    <span className="tabular-nums">
                      {formatNumber(group.items.length, language)}
                    </span>
                  </h3>
                )}
                <ul>
                  {group.items.map((entry) => {
                    const cooldown = cooldownFor(entry.id)
                    return (
                      <li
                        key={entry.id}
                        className="flex items-center gap-2 border-t border-border first:border-t-0 hover:bg-hover/40"
                      >
                        <button
                          type="button"
                          onClick={() => {
                            setSelectedModelId(entry.id)
                          }}
                          className="flex min-w-0 flex-1 items-center gap-3 px-5 py-3 text-left focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-primary"
                        >
                          <div className="min-w-0 flex-1">
                            <div className="flex flex-wrap items-baseline gap-x-2 gap-y-1">
                              <span className="text-sm font-medium whitespace-nowrap text-foreground">
                                {entry.name}
                              </span>
                              {entry.name !== entry.id && (
                                <code className="font-mono text-xs text-foreground-muted">
                                  {entry.id}
                                </code>
                              )}
                            </div>
                            {entry.info && entry.info.capabilities.length > 0 && (
                              <span className="mt-1 block truncate text-xs text-foreground-muted">
                                {entry.info.capabilities.join(' · ')}
                              </span>
                            )}
                          </div>
                          {cooldown ? (
                            <Badge tone="warning">
                              {fill(m.cooling, {
                                time: formatDateTime(new Date(cooldown.until), now, language),
                              })}
                            </Badge>
                          ) : (
                            <Badge tone="success">{m.available}</Badge>
                          )}
                          <ChevronRight
                            size={14}
                            aria-hidden
                            className="shrink-0 text-foreground-subtle"
                          />
                        </button>
                        {cooldown && (
                          <div className="pr-4">
                            <Button
                              size="sm"
                              variant="ghost"
                              loading={
                                clearCooldown.isPending &&
                                clearCooldown.variables.scope === entry.id
                              }
                              onClick={() => {
                                clearCooldown.mutate({
                                  account: account.account_id,
                                  scope: entry.id,
                                })
                              }}
                            >
                              {m.clearCooldown}
                            </Button>
                          </div>
                        )}
                      </li>
                    )
                  })}
                </ul>
              </section>
            ))}
          </div>
        )}
      </Card>

      <Card>
        <CardHeader title={m.runtimeInfo} />
        <dl className="grid gap-4 px-5 py-5 text-sm sm:grid-cols-3">
          <div className="flex flex-col gap-1">
            <dt className="text-foreground-muted">{m.contextWindow}</dt>
            <dd className="font-medium">
              {account.context_window ? formatNumber(account.context_window, language) : m.none}
            </dd>
          </div>
          <div className="flex flex-col gap-1">
            <dt className="text-foreground-muted">{m.pending}</dt>
            <dd className="font-medium tabular-nums">{account.pending}</dd>
          </div>
          <div className="flex min-w-0 flex-col gap-1">
            <dt className="text-foreground-muted">{m.proxy}</dt>
            <Tooltip overflow label={account.proxy}>
              <dd className="truncate font-mono">
                <ProxyValue account={account} source />
              </dd>
            </Tooltip>
          </div>
          <div className="flex flex-col gap-1">
            <dt className="text-foreground-muted">{m.readyAt}</dt>
            <dd className="font-medium">
              {account.ready_at
                ? formatDateTime(new Date(account.ready_at), now, language)
                : m.none}
            </dd>
          </div>
          <div className="flex flex-col gap-1">
            <dt className="text-foreground-muted">{m.lastUsed}</dt>
            <dd className="font-medium">
              {account.last_used
                ? formatDateTime(new Date(account.last_used), now, language)
                : m.never}
            </dd>
          </div>
          <div className="flex flex-col gap-1">
            <dt className="text-foreground-muted">{m.consecutiveFailures}</dt>
            <dd className="font-medium tabular-nums">{account.consecutive_failures}</dd>
          </div>
          {account.last_error && (
            <div className="flex min-w-0 flex-col gap-1 sm:col-span-3">
              <dt className="text-foreground-muted">
                {m.lastError}
                {account.last_error_at &&
                  ' · ' + formatDateTime(new Date(account.last_error_at), now, language)}
              </dt>
              <dd>
                <ClampText className="font-medium break-words">
                  {serverText(account.last_error)}
                </ClampText>
              </dd>
            </div>
          )}
        </dl>
      </Card>
      {proxyOpen && (
        <ProxyDialog
          title={m.editProxy}
          initial={account.fixed_proxy_id ?? account.fixed_proxy ?? ''}
          pending={saveProxy.isPending}
          onSave={(proxy) => {
            saveProxy.mutate({
              proxy,
              current: account.fixed_proxy_id ?? account.fixed_proxy ?? '',
            })
          }}
          onClose={() => {
            setProxyOpen(false)
          }}
        />
      )}
      <ModelDetailSheet
        model={selectedModel}
        onClose={() => {
          setSelectedModelId(null)
        }}
      />
    </>
  )
}
