import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Check, ChevronDown, FolderOpen, X } from 'lucide-react'
import { Fragment, type ReactNode, useEffect, useState } from 'react'

import { Badge, type BadgeTone, Tag } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Callout } from '@/components/ui/callout'
import { ClampText } from '@/components/ui/clamp'
import { Collapse } from '@/components/ui/collapse'
import { CopyButton } from '@/components/ui/copy-button'
import { HelpTip } from '@/components/ui/help-tip'
import { Input } from '@/components/ui/input'
import { Card, CardEmpty, CardHeader, CountBadge, PageHeader } from '@/components/ui/page'
import { Select } from '@/components/ui/select'
import { ErrorState, PagePlaceholder } from '@/components/ui/states'
import { Switch } from '@/components/ui/switch'
import { Table, Td, Th } from '@/components/ui/table'
import { toast } from '@/components/ui/toast'
import { Tooltip } from '@/components/ui/tooltip'
import { useDirectoryPicker } from '@/features/settings/DirectoryDialog'
import { setSettingsDirty } from '@/features/settings/dirty'
import { settingsMessages } from '@/features/settings/messages'
import { configKey, localMCPKey, useConfig, useLocalMCP } from '@/features/settings/queries'
import { LeaveGuard, SaveBar } from '@/features/settings/SaveBar'
import type { ConfigPatch, LocalMCPArguments, ServiceConfig } from '@/features/settings/types'
import { validateLocalMCP } from '@/features/settings/validate'
import { api } from '@/lib/api'
import { useKeepPage } from '@/lib/desktop'
import { fill, serverText, useI18n, useMessages } from '@/lib/i18n'

// localKeys 是本页编辑并保存的配置项
const localKeys = [
  'local_mcp_enabled',
  'local_mcp_dir',
  'local_mcp_mode',
  'local_mcp_allow_command',
  'local_mcp_public_url',
  'local_mcp_listen_addr',
] as const

// callTone 是调用记录各状态的标签语气
const callTone: Record<string, BadgeTone> = {
  ok: 'success',
  denied: 'warning',
  timeout: 'error',
  error: 'error',
}

// LockTag 是由环境变量或启动参数决定、不能在页面修改的配置项标记
function LockTag({ envKey, source }: { envKey: string; source: 'env' | 'flag' | undefined }) {
  const m = useMessages(settingsMessages)
  if (!source) return null
  return (
    <Tooltip label={source === 'env' ? fill(m.lockedEnvHint, { key: envKey }) : m.lockedFlagHint}>
      <button type="button" className="inline-flex cursor-default align-middle">
        <Tag>{source === 'env' ? m.lockedEnv : m.lockedFlag}</Tag>
      </button>
    </Tooltip>
  )
}

// SettingRow 是设置卡片中的一行：左侧名称、说明提示与锁定标记，右侧控件，格式错误显示在控件下方
function SettingRow({
  id,
  envKey,
  locked,
  label,
  hint,
  wide = false,
  error,
  children,
}: {
  id: string
  envKey: string
  locked: 'env' | 'flag' | undefined
  label: string
  hint: ReactNode
  wide?: boolean
  error?: string | undefined
  children: ReactNode
}) {
  const m = useMessages(settingsMessages)
  return (
    <div className="flex flex-col gap-3 px-5 py-4 md:flex-row md:items-start md:justify-between md:gap-6">
      <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 md:pt-[6px]">
        <label htmlFor={id} className="text-base">
          {label}
        </label>
        <HelpTip label={fill(m.helpFor, { name: label })}>{hint}</HelpTip>
        <LockTag envKey={envKey} source={locked} />
      </div>
      <div
        className={
          'flex w-full min-w-0 shrink-0 flex-col items-end gap-1 ' +
          (wide ? 'md:w-[520px]' : 'md:w-[260px]')
        }
      >
        <fieldset
          disabled={Boolean(locked)}
          className="flex w-full min-w-0 items-center justify-end gap-2"
        >
          {children}
        </fieldset>
        {error && (
          <p id={id + '-error'} role="alert" className="self-start text-xs text-error-text">
            {error}
          </p>
        )}
      </div>
    </div>
  )
}

// StatusRow 是连接卡片中的一行：左侧名称，右侧当前状态
function StatusRow({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex flex-col gap-2 px-5 py-4 md:flex-row md:items-start md:gap-6">
      <dt className="shrink-0 text-base md:w-[200px] md:pt-[2px]">{label}</dt>
      <dd className="flex min-w-0 flex-1 flex-col gap-1 text-sm">{children}</dd>
    </div>
  )
}

// ApprovalDetail 是待批准写操作的完整内容：写文件的正文、编辑前后的差异或命令全文，默认收起
function ApprovalDetail({
  id,
  tool,
  args,
  open,
  onToggle,
}: {
  id: string
  tool: string
  args: LocalMCPArguments
  open: boolean
  onToggle: () => void
}) {
  const m = useMessages(settingsMessages)
  const region = 'approval-' + id
  const lines = (text: string | undefined) => (text ?? '').split('\n')
  return (
    <div className="w-full">
      <Button
        variant="link"
        size="sm"
        aria-expanded={open}
        aria-controls={region}
        onClick={onToggle}
      >
        {open ? m.localMCPHideContent : m.localMCPShowContent}
        <ChevronDown
          size={14}
          aria-hidden
          className={'transition-transform ' + (open ? 'rotate-180' : '')}
        />
      </Button>
      <Collapse open={open} id={region}>
        <pre className="mt-1 max-h-[240px] overflow-auto rounded-sm border border-border bg-surface p-2 font-mono text-xs leading-5 wrap-anywhere whitespace-pre-wrap">
          {tool === 'edit_file' ? (
            <>
              {lines(args.old_text).map((line, index) => (
                <span key={'-' + String(index)} className="block bg-error-soft text-error-text">
                  {'- ' + line}
                </span>
              ))}
              {lines(args.new_text).map((line, index) => (
                <span key={'+' + String(index)} className="block bg-success-soft text-success-text">
                  {'+ ' + line}
                </span>
              ))}
            </>
          ) : tool === 'run_command' ? (
            args.command
          ) : tool === 'write_file' ? (
            args.content
          ) : (
            JSON.stringify(args, null, 2)
          )}
        </pre>
      </Collapse>
    </div>
  )
}

// LocalMCPPage 是本机工具页：顶部总开关，开启后依次为待批准的写操作、工作目录与权限设置、公网入口与可用模型、账号登记状态与最近调用；设置改动由本页的保存栏保存
export function LocalMCPPage() {
  const m = useMessages(settingsMessages)
  const { language } = useI18n()
  const client = useQueryClient()
  const config = useConfig()
  const status = useLocalMCP(config.data?.local_mcp_enabled ?? false).data
  const [edited, setEdited] = useState<ServiceConfig | null>(null)
  const directory = useDirectoryPicker()
  // openItems 记录展开了内容或原因的待批准项与调用记录，键带 pending: 或 call: 前缀
  const [openItems, setOpenItems] = useState(new Set<string>())
  const dirty =
    edited !== null &&
    config.data !== undefined &&
    localKeys.some((key) => edited[key] !== config.data[key])
  useKeepPage(dirty)
  useEffect(() => {
    setSettingsDirty('/local-tools', dirty, () => {
      setEdited(null)
    })
    return () => {
      setSettingsDirty('/local-tools', false)
    }
  }, [dirty])
  const save = useMutation({
    mutationFn: (patch: ConfigPatch) =>
      api<ServiceConfig>('/api/config', { method: 'PUT', json: patch }),
    onSuccess: (data) => {
      client.setQueryData(configKey, data)
      void client.invalidateQueries({ queryKey: localMCPKey })
      setEdited(null)
      toast({ tone: 'success', title: m.saved })
    },
    onError: (error) => {
      toast({ tone: 'error', title: m.saveFailed, detail: error.message })
    },
  })
  const resolveApproval = useMutation({
    mutationFn: ({ id, allow }: { id: string; allow: boolean }) =>
      api('/api/local-mcp/approvals/' + encodeURIComponent(id), {
        method: 'POST',
        json: { allow },
      }),
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: localMCPKey })
    },
    onError: (error) => {
      toast({ tone: 'error', title: m.localMCPActionFailed, detail: error.message })
    },
  })

  if (config.isPending) {
    return (
      <PagePlaceholder
        title={m.localMCPTitle}
        description={m.localMCPDescription}
        label={m.localMCPTitle}
      />
    )
  }
  if (config.isError) {
    return (
      <ErrorState
        title={m.localMCPTitle}
        error={config.error}
        retryLabel={m.retry}
        onRetry={() => void config.refetch()}
      />
    )
  }

  const original = config.data
  const value = edited ?? original
  const locked = original.locked
  const set = <K extends (typeof localKeys)[number]>(key: K, next: ServiceConfig[K]) => {
    setEdited({ ...value, [key]: next })
  }
  const patch = Object.fromEntries(
    localKeys.filter((key) => value[key] !== original[key]).map((key) => [key, value[key]]),
  ) as ConfigPatch
  const problems = validateLocalMCP(value)
  const toggle = (key: string) => {
    setOpenItems((current) => {
      const next = new Set(current)
      if (next.has(key)) next.delete(key)
      else next.add(key)
      return next
    })
  }
  const callStatus: Record<string, string> = {
    ok: m.localMCPStatusOk,
    error: m.localMCPStatusError,
    denied: m.localMCPStatusDenied,
    timeout: m.localMCPStatusTimeout,
  }
  const formatTime = (iso?: string) => {
    if (!iso) return ''
    try {
      return new Intl.DateTimeFormat(language, {
        hour: '2-digit',
        minute: '2-digit',
        second: '2-digit',
      }).format(new Date(iso))
    } catch {
      return iso
    }
  }
  const running = status?.enabled === true ? status : undefined
  const publicURL = running?.tunnel_url ?? running?.public_url ?? ''
  const tunnelLabel =
    running?.tunnel_mode === 'custom' ? m.localMCPTunnelCustom : m.localMCPTunnelSSH

  return (
    <>
      <PageHeader
        title={m.localMCPTitle}
        description={m.localMCPDescription}
        actions={
          <span className="flex items-center gap-2">
            <label htmlFor="local_mcp_enabled" className="text-base">
              {m.localMCPEnabled}
            </label>
            <HelpTip label={fill(m.helpFor, { name: m.localMCPEnabled })}>
              {m.localMCPEnabledHint}
            </HelpTip>
            <LockTag envKey="LOCAL_MCP_ENABLED" source={locked.LOCAL_MCP_ENABLED} />
            <Switch
              id="local_mcp_enabled"
              checked={value.local_mcp_enabled}
              disabled={Boolean(locked.LOCAL_MCP_ENABLED)}
              onCheckedChange={(next) => {
                set('local_mcp_enabled', next)
              }}
            />
          </span>
        }
      />

      {running && running.pending.length > 0 && (
        <Card>
          <CardHeader
            title={m.localMCPPending}
            actions={<CountBadge>{running.pending.length}</CountBadge>}
          />
          <ul className="flex max-h-[480px] flex-col divide-y divide-border overflow-y-auto">
            {running.pending.map((item) => (
              <li
                key={item.id}
                className="flex flex-wrap items-center justify-between gap-2 px-5 py-3 text-sm"
              >
                <div className="min-w-0 flex-1">
                  <span className="font-mono font-medium">{item.tool}</span>
                  <span className="ml-2 font-mono text-xs wrap-anywhere text-foreground-muted">
                    {item.summary}
                  </span>
                </div>
                <div className="flex shrink-0 items-center gap-2">
                  <Button
                    size="sm"
                    variant="primary"
                    loading={resolveApproval.isPending}
                    onClick={() => {
                      resolveApproval.mutate({ id: item.id, allow: true })
                    }}
                  >
                    <Check size={14} aria-hidden />
                    {m.localMCPAllow}
                  </Button>
                  <Button
                    size="sm"
                    variant="secondary"
                    loading={resolveApproval.isPending}
                    onClick={() => {
                      resolveApproval.mutate({ id: item.id, allow: false })
                    }}
                  >
                    <X size={14} aria-hidden />
                    {m.localMCPDeny}
                  </Button>
                </div>
                {item.arguments && (
                  <ApprovalDetail
                    id={item.id}
                    tool={item.tool}
                    args={item.arguments}
                    open={openItems.has('pending:' + item.id)}
                    onToggle={() => {
                      toggle('pending:' + item.id)
                    }}
                  />
                )}
              </li>
            ))}
          </ul>
        </Card>
      )}

      {value.local_mcp_enabled && (
        <Card>
          <CardHeader title={m.title} />
          <div className="flex flex-col divide-y divide-border">
            <SettingRow
              id="local_mcp_dir"
              envKey="LOCAL_MCP_DIR"
              locked={locked.LOCAL_MCP_DIR}
              label={m.localMCPDir}
              hint={m.localMCPDirHint}
              wide
              error={problems.dir ? m.errorLocalMCPDir : undefined}
            >
              <Input
                id="local_mcp_dir"
                value={value.local_mcp_dir}
                placeholder={m.localMCPDirPlaceholder}
                aria-invalid={problems.dir ? true : undefined}
                aria-describedby="local_mcp_dir-error"
                className="font-mono"
                onChange={(event) => {
                  set('local_mcp_dir', event.target.value)
                }}
              />
              <Tooltip label={m.browse}>
                <Button
                  type="button"
                  variant="secondary"
                  size="icon"
                  aria-label={m.browse}
                  disabled={directory.picking}
                  onClick={() => {
                    directory.browse(
                      value.local_mcp_dir.trim(),
                      (path) => {
                        set('local_mcp_dir', path)
                      },
                      m.localMCPBrowseTitle,
                    )
                  }}
                >
                  <FolderOpen size={16} aria-hidden />
                </Button>
              </Tooltip>
            </SettingRow>
            <SettingRow
              id="local_mcp_mode"
              envKey="LOCAL_MCP_MODE"
              locked={locked.LOCAL_MCP_MODE}
              label={m.localMCPMode}
              hint={m.localMCPModeHint}
            >
              <Select
                id="local_mcp_mode"
                label={m.localMCPMode}
                value={value.local_mcp_mode}
                className="w-full"
                onValueChange={(next) => {
                  set('local_mcp_mode', next)
                }}
                options={[
                  { value: 'readonly', label: m.localMCPModeReadonly },
                  { value: 'confirm', label: m.localMCPModeConfirm },
                  { value: 'auto', label: m.localMCPModeAuto },
                ]}
              />
            </SettingRow>
            {value.local_mcp_mode !== 'readonly' && (
              <SettingRow
                id="local_mcp_allow_command"
                envKey="LOCAL_MCP_ALLOW_COMMAND"
                locked={locked.LOCAL_MCP_ALLOW_COMMAND}
                label={m.localMCPAllowCommand}
                hint={m.localMCPAllowCommandHint}
              >
                <span className="flex items-center gap-2 text-sm text-foreground-muted">
                  <span aria-hidden>{value.local_mcp_allow_command ? m.on : m.off}</span>
                  <Switch
                    id="local_mcp_allow_command"
                    checked={value.local_mcp_allow_command}
                    onCheckedChange={(next) => {
                      set('local_mcp_allow_command', next)
                    }}
                  />
                </span>
              </SettingRow>
            )}
            <SettingRow
              id="local_mcp_public_url"
              envKey="LOCAL_MCP_PUBLIC_URL"
              locked={locked.LOCAL_MCP_PUBLIC_URL}
              label={m.localMCPPublicURL}
              hint={m.localMCPPublicURLHint}
              wide
              error={problems.publicURL ? m.errorLocalMCPPublicURL : undefined}
            >
              <Input
                id="local_mcp_public_url"
                value={value.local_mcp_public_url}
                placeholder={m.localMCPPublicURLPlaceholder}
                aria-invalid={problems.publicURL ? true : undefined}
                aria-describedby="local_mcp_public_url-error"
                className="font-mono"
                onChange={(event) => {
                  set('local_mcp_public_url', event.target.value)
                }}
              />
            </SettingRow>
            {value.local_mcp_public_url.trim() === '' ? (
              <div className="px-5 py-3">
                <Callout tone="warning">{m.localMCPTunnelNotice}</Callout>
              </div>
            ) : (
              <SettingRow
                id="local_mcp_listen_addr"
                envKey="LOCAL_MCP_LISTEN_ADDR"
                locked={locked.LOCAL_MCP_LISTEN_ADDR}
                label={m.localMCPListenAddr}
                hint={m.localMCPListenAddrHint}
                error={problems.listen ? m.errorLocalMCPListen : undefined}
              >
                <Input
                  id="local_mcp_listen_addr"
                  value={value.local_mcp_listen_addr}
                  placeholder="127.0.0.1:8018"
                  aria-invalid={problems.listen ? true : undefined}
                  aria-describedby="local_mcp_listen_addr-error"
                  className="font-mono"
                  onChange={(event) => {
                    set('local_mcp_listen_addr', event.target.value)
                  }}
                />
              </SettingRow>
            )}
          </div>
        </Card>
      )}

      {running && (
        <Card>
          <CardHeader title={m.localMCPConnection} />
          <dl className="flex flex-col divide-y divide-border">
            <StatusRow label={m.localMCPEntry}>
              <div className="flex flex-wrap items-center gap-2">
                {running.tunnel_error ? (
                  <Badge tone="error">{m.localMCPTunnelFailed}</Badge>
                ) : publicURL ? (
                  <>
                    <Badge tone="success">{tunnelLabel}</Badge>
                    <code className="max-w-full truncate font-mono text-xs">{publicURL}</code>
                    <CopyButton
                      value={publicURL}
                      label={m.localMCPCopy}
                      copiedLabel={m.localMCPCopied}
                    />
                  </>
                ) : (
                  <Badge tone="neutral">{m.localMCPTunnelConnecting}</Badge>
                )}
              </div>
              {running.tunnel_error && (
                <ClampText lines={2} className="text-xs wrap-anywhere text-error-text">
                  {serverText(running.tunnel_error)}
                </ClampText>
              )}
              {publicURL && running.tunnel_expires_at && (
                <span className="text-xs text-foreground-muted">
                  {fill(m.localMCPExpiresAt, { time: formatTime(running.tunnel_expires_at) })}
                </span>
              )}
            </StatusRow>
            {running.tunnel_mode === 'custom' && running.local_target && (
              <StatusRow label={m.localMCPForwardTarget}>
                <div className="flex flex-wrap items-center gap-2">
                  <code className="max-w-full truncate font-mono text-xs">
                    {running.local_target}
                  </code>
                  <CopyButton
                    value={running.local_target}
                    label={m.localMCPCopy}
                    copiedLabel={m.localMCPCopied}
                  />
                </div>
                <span className="text-xs text-foreground-muted">{m.localMCPForwardHint}</span>
              </StatusRow>
            )}
            {running.models.length > 0 && (
              <StatusRow label={m.localMCPModels}>
                <div className="flex max-h-[140px] flex-wrap gap-2 overflow-y-auto">
                  {running.models.map((id) => (
                    <span
                      key={id}
                      className="inline-flex items-center gap-1 rounded-sm border border-border bg-muted/40 py-[2px] pr-1 pl-2 font-mono text-xs"
                    >
                      <span>{id}</span>
                      <CopyButton
                        value={id}
                        label={m.localMCPCopy}
                        copiedLabel={m.localMCPCopied}
                      />
                    </span>
                  ))}
                </div>
              </StatusRow>
            )}
          </dl>
        </Card>
      )}

      {running && (
        <Card>
          <CardHeader title={m.localMCPAccounts} />
          {running.accounts.length === 0 ? (
            <CardEmpty>{m.localMCPAccountsEmpty}</CardEmpty>
          ) : (
            <div className="max-h-[320px] overflow-y-auto">
              <Table label={m.localMCPAccounts}>
                <thead>
                  <tr>
                    <Th>{m.localMCPAccountCol}</Th>
                    <Th>{m.poolState}</Th>
                    <Th>{m.localMCPDetailCol}</Th>
                  </tr>
                </thead>
                <tbody>
                  {running.accounts.map((acc) => {
                    const ready = acc.registered && acc.permissions_ok
                    return (
                      <tr key={acc.account_id}>
                        <Td className="font-mono whitespace-nowrap">{acc.account_id}</Td>
                        <Td className="whitespace-nowrap">
                          {ready ? (
                            <Badge tone="success">{m.localMCPReady}</Badge>
                          ) : acc.registered ? (
                            <Badge tone="warning">{m.localMCPAuthorizing}</Badge>
                          ) : (
                            <Badge tone="error">{m.localMCPUnavailable}</Badge>
                          )}
                        </Td>
                        <Td className="min-w-[200px] text-xs text-foreground-muted">
                          {acc.reason && (
                            <ClampText lines={2} className="wrap-anywhere text-error-text">
                              {serverText(acc.reason)}
                            </ClampText>
                          )}
                        </Td>
                      </tr>
                    )
                  })}
                </tbody>
              </Table>
            </div>
          )}
        </Card>
      )}

      {running && (
        <Card>
          <CardHeader title={m.localMCPCalls} />
          {running.calls.length === 0 ? (
            <CardEmpty>{m.localMCPCallsEmpty}</CardEmpty>
          ) : (
            <div className="max-h-[400px] overflow-y-auto">
              <Table label={m.localMCPCalls}>
                <thead>
                  <tr>
                    <Th>{m.localMCPToolCol}</Th>
                    <Th>{m.localMCPDetailCol}</Th>
                    <Th>{m.poolState}</Th>
                    <Th className="text-right">{m.poolLatency}</Th>
                  </tr>
                </thead>
                <tbody>
                  {running.calls.slice(0, 20).map((call) => {
                    const key = 'call:' + call.id
                    const failed = Boolean(call.error) && call.status !== 'ok'
                    return (
                      <Fragment key={call.id}>
                        <tr>
                          <Td className="font-mono whitespace-nowrap">{call.tool}</Td>
                          <Td className="max-w-cell font-mono text-xs text-foreground-muted">
                            <Tooltip overflow label={call.summary}>
                              <span className="block truncate">{call.summary}</span>
                            </Tooltip>
                          </Td>
                          <Td className="whitespace-nowrap">
                            <span className="inline-flex items-center gap-1">
                              <Badge tone={callTone[call.status] ?? 'error'}>
                                {callStatus[call.status] ?? call.status}
                              </Badge>
                              {failed && (
                                <Tooltip
                                  label={
                                    openItems.has(key) ? m.localMCPHideReason : m.localMCPShowReason
                                  }
                                >
                                  <Button
                                    variant="ghost"
                                    size="icon"
                                    aria-label={
                                      openItems.has(key)
                                        ? m.localMCPHideReason
                                        : m.localMCPShowReason
                                    }
                                    aria-expanded={openItems.has(key)}
                                    onClick={() => {
                                      toggle(key)
                                    }}
                                  >
                                    <ChevronDown
                                      size={14}
                                      aria-hidden
                                      className={
                                        'transition-transform ' +
                                        (openItems.has(key) ? 'rotate-180' : '')
                                      }
                                    />
                                  </Button>
                                </Tooltip>
                              )}
                            </span>
                          </Td>
                          <Td className="text-right whitespace-nowrap text-foreground-muted">
                            {String(call.duration_ms) + ' ms'}
                          </Td>
                        </tr>
                        {failed && openItems.has(key) && (
                          <tr>
                            <Td colSpan={4} className="bg-muted/30">
                              <pre className="max-h-[160px] overflow-auto font-mono text-xs wrap-anywhere whitespace-pre-wrap text-error-text">
                                {serverText(call.error ?? '')}
                              </pre>
                            </Td>
                          </tr>
                        )}
                      </Fragment>
                    )
                  })}
                </tbody>
              </Table>
            </div>
          )}
        </Card>
      )}

      {dirty && (
        <SaveBar
          invalid={problems.dir || problems.publicURL || problems.listen}
          saving={save.isPending}
          onDiscard={() => {
            setEdited(null)
          }}
          onSave={() => {
            save.mutate(patch)
          }}
        />
      )}
      <LeaveGuard dirty={dirty} />
      {directory.dialog}
    </>
  )
}
