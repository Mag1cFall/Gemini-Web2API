import antigravityIcon from '@lobehub/icons-static-svg/icons/antigravity-color.svg'
import cherryStudioIcon from '@lobehub/icons-static-svg/icons/cherrystudio-color.svg'
import claudeCodeIcon from '@lobehub/icons-static-svg/icons/claudecode-color.svg'
import codexIcon from '@lobehub/icons-static-svg/icons/codex-color.svg'
import deepSeekIcon from '@lobehub/icons-static-svg/icons/deepseek-color.svg'
import magpieIcon from '@lobehub/icons-static-svg/icons/magpie.svg'
import openClawIcon from '@lobehub/icons-static-svg/icons/openclaw-color.svg'
import opencodeIcon from '@lobehub/icons-static-svg/icons/opencode.svg'
import sillyTavernIcon from '@lobehub/icons-static-svg/icons/sillytavern.svg'
import { Bot, ChevronDown, CircleAlert, CircleCheck, ExternalLink, Terminal } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import { Link, useSearchParams } from 'react-router'

import { appMessages } from '@/app/messages'
import { Button } from '@/components/ui/button'
import { Callout } from '@/components/ui/callout'
import { ClampText } from '@/components/ui/clamp'
import { CodeBlock } from '@/components/ui/code-block'
import { CopyButton } from '@/components/ui/copy-button'
import { Card, CardHeader, PageHeader } from '@/components/ui/page'
import { Segmented } from '@/components/ui/segmented'
import { Select } from '@/components/ui/select'
import { ErrorState, PagePlaceholder } from '@/components/ui/states'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { Tooltip } from '@/components/ui/tooltip'
import { connectMessages } from '@/features/connect/messages'
import ompIcon from '@/features/connect/omp.svg'
import piIcon from '@/features/connect/pi.svg'
import {
  type ApiProtocol,
  apiProtocols,
  displayPath,
  routeLabel,
  routeProtocols,
  useRoutes,
} from '@/features/connect/routes'
import {
  agentPrompt,
  agyConfig,
  agyEnv,
  ccSwitchClaude,
  ccSwitchCodex,
  ccSwitchOpenClaw,
  ccSwitchOpenCode,
  cherryHost,
  claudeEnv,
  claudeSettings,
  type ClaudeTiers,
  type ClientProtocol,
  clientProtocolNames,
  codexConfig,
  codexEnv,
  curlAnthropic,
  curlGemini,
  curlOpenai,
  dshEnv,
  dshPatch,
  dshProtocols,
  homeFile,
  magpieImport,
  magpieLink,
  ompEnv,
  ompModels,
  openclawConfig,
  opencodeConfig,
  piConfig,
  piEnv,
  type Shell,
  type SnippetInput,
} from '@/features/connect/snippets'
import { useModels } from '@/features/models/queries'
import type { Model } from '@/features/models/types'
import { parseError } from '@/features/playground/protocols'
import {
  maskKey,
  modelsForKey,
  parseAccountBindings,
  splitApiKeys,
} from '@/features/settings/apiKeys'
import { useConfig } from '@/features/settings/queries'
import { appURL, serviceURL } from '@/lib/api'
import { localizeError } from '@/lib/errorMessages'
import { formatDuration } from '@/lib/format'
import { fill, useI18n, useMessages } from '@/lib/i18n'
import { markEndpointCopied } from '@/lib/onboarding'

// clients 是提供配置的客户端
const clients = [
  'claude-code',
  'codex',
  'opencode',
  'openclaw',
  'omp',
  'pi',
  'dsh',
  'agy',
  'magpie',
  'cherry-studio',
  'sillytavern',
  'curl',
  'agent',
] as const
type Client = (typeof clients)[number]

// clientNames 是客户端的固定显示名（AI Agent 随界面语言翻译）
const clientNames: Record<Exclude<Client, 'agent'>, string> = {
  'claude-code': 'Claude Code',
  codex: 'Codex',
  opencode: 'OpenCode',
  openclaw: 'OpenClaw',
  omp: 'omp',
  pi: 'pi',
  dsh: 'dsh',
  agy: 'Antigravity CLI',
  magpie: 'Magpie',
  'cherry-studio': 'Cherry Studio',
  sillytavern: 'SillyTavern',
  curl: 'curl',
}

// everyProtocol 是四种接入协议，Chat Completions 为默认
const everyProtocol: ClientProtocol[] = ['chat', 'responses', 'anthropic', 'gemini']

// clientProtocols 是可选接入协议的客户端与可选的协议，第一个为默认
const clientProtocols: Partial<Record<Client, ClientProtocol[]>> = {
  opencode: everyProtocol,
  openclaw: everyProtocol,
  omp: ['gemini', 'chat', 'responses', 'anthropic'],
  pi: everyProtocol,
  dsh: dshProtocols,
  'cherry-studio': ['chat', 'responses', 'gemini', 'anthropic'],
  sillytavern: ['gemini', 'chat'],
}

// ClientIcon 是客户端标签前的图标，单色图标以遮罩跟随文字颜色
function ClientIcon({ client }: { client: Client }) {
  if (client === 'curl') return <Terminal size={16} aria-hidden />
  if (client === 'agent') return <Bot size={16} aria-hidden />
  if (
    client === 'opencode' ||
    client === 'sillytavern' ||
    client === 'omp' ||
    client === 'magpie'
  ) {
    const mask = {
      opencode: opencodeIcon,
      sillytavern: sillyTavernIcon,
      omp: ompIcon,
      magpie: magpieIcon,
    }[client]
    return (
      <span
        aria-hidden
        className="size-4 bg-current"
        style={{ mask: `url("${mask}") center / contain no-repeat` }}
      />
    )
  }
  const src = {
    'claude-code': claudeCodeIcon,
    codex: codexIcon,
    openclaw: openClawIcon,
    'cherry-studio': cherryStudioIcon,
    pi: piIcon,
    dsh: deepSeekIcon,
    agy: antigravityIcon,
  }[client]
  return <img src={src} alt="" className="size-4" />
}

// endpointBases 是各协议 SDK 填写的 base URL
function endpointBases(origin: string): Record<ApiProtocol, string> {
  return { openai: origin + '/v1', anthropic: origin, gemini: origin, mcp: origin + '/mcp' }
}

// methodTones 是接口方法标签的颜色
const methodTones: Record<string, string> = {
  GET: 'text-success-text',
  POST: 'text-primary',
  PUT: 'text-warning-text',
  DELETE: 'text-error-text',
}

// EndpointList 列出 OpenAI、Anthropic、Gemini 与 MCP 的 base URL，每种协议可展开服务注册的全部接口、方法与用途；复制地址即完成概览引导的第二步
function EndpointList() {
  const m = useMessages(connectMessages)
  const routes = useRoutes()
  const [open, setOpen] = useState<ReadonlySet<ApiProtocol>>(new Set())
  const hints = {
    openai: m.openaiHint,
    anthropic: m.anthropicHint,
    gemini: m.geminiHint,
    mcp: m.mcpHint,
  }
  const bases = endpointBases(serviceURL)
  return (
    <>
      {routes.isError && (
        <div className="px-5 pt-3">
          <Callout tone="error" role="alert">
            <ClampText className="wrap-anywhere">
              {fill(m.routesFailed, { message: routes.error.message })}
            </ClampText>
          </Callout>
        </div>
      )}
      <ul className="flex flex-col divide-y divide-border">
        {apiProtocols.map((protocol) => {
          const items = (routes.data ?? []).filter((route) =>
            routeProtocols(route).includes(protocol),
          )
          const expanded = open.has(protocol)
          return (
            <li
              key={protocol}
              className="grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3 gap-y-1 px-5 py-3 sm:grid-cols-[160px_minmax(0,1fr)_auto]"
            >
              <div className="min-w-0 max-sm:col-span-2">
                <span className="block text-sm font-medium">{m[protocol]}</span>
                <span className="block text-xs text-foreground-muted">{hints[protocol]}</span>
              </div>
              <Tooltip overflow label={bases[protocol]}>
                <code className="block min-w-0 truncate font-mono text-sm select-all">
                  {bases[protocol]}
                </code>
              </Tooltip>
              <div className="flex items-center gap-1">
                <CopyButton
                  value={bases[protocol]}
                  label={fill(m.copyUrl, { name: m[protocol] })}
                  copiedLabel={m.copied}
                  onCopied={markEndpointCopied}
                />
                <Button
                  variant="ghost"
                  size="sm"
                  aria-expanded={expanded}
                  aria-controls={'endpoint-' + protocol}
                  disabled={items.length === 0}
                  onClick={() => {
                    setOpen((current) => {
                      const next = new Set(current)
                      if (expanded) next.delete(protocol)
                      else next.add(protocol)
                      return next
                    })
                  }}
                >
                  {fill(m.routeCount, { count: items.length })}
                  <ChevronDown
                    size={14}
                    aria-hidden
                    className={'transition-transform ' + (expanded ? 'rotate-180' : '')}
                  />
                </Button>
              </div>
              {expanded && (
                <ul
                  id={'endpoint-' + protocol}
                  aria-label={m.routes}
                  className="col-span-full flex flex-col pt-2"
                >
                  {items.map((route) => {
                    const label = routeLabel(route)
                    return (
                      <li
                        key={route.method + ' ' + route.path}
                        className="grid grid-cols-[4rem_minmax(0,1fr)] items-baseline gap-x-2 gap-y-[2px] py-1 sm:grid-cols-[4rem_minmax(0,1fr)_minmax(0,1fr)]"
                      >
                        <span
                          className={
                            'font-mono text-xs font-semibold ' +
                            (methodTones[route.method] ?? 'text-foreground-muted')
                          }
                        >
                          {route.method}
                        </span>
                        <code className="font-mono text-xs wrap-anywhere">
                          {displayPath(route.path)}
                        </code>
                        {label && (
                          <span className="text-xs text-foreground-muted max-sm:col-start-2">
                            {m[label]}
                          </span>
                        )}
                      </li>
                    )
                  })}
                </ul>
              )}
            </li>
          )
        })}
      </ul>
    </>
  )
}

// ModelSelect 是带标题的模型下拉框
function ModelSelect({
  id,
  label,
  value,
  models,
  onChange,
  fullWidth = false,
}: {
  id: string
  label: string
  value: string
  models: Model[]
  onChange: (value: string) => void
  fullWidth?: boolean
}) {
  return (
    <div className="flex min-w-0 flex-col gap-1">
      <label htmlFor={id} className="text-xs text-foreground-muted">
        {label}
      </label>
      <Select
        id={id}
        label={label}
        value={value}
        onValueChange={onChange}
        options={models.map((model) => ({ value: model.id, label: model.id }))}
        className={fullWidth ? 'w-full font-mono' : 'w-full font-mono sm:w-[256px]'}
      />
    </div>
  )
}

// TestResult 是连通测试中一个请求的结果
interface TestResult {
  request: string
  ok: boolean
  detail: string
  elapsed: number
}

// ConnectionTest 用当前 API key 读取 /v1/models，成功后向所选模型发一次最短的 Chat Completions 请求，逐条显示请求、结果与耗时，models 是该 key 能请求的模型
function ConnectionTest({ apiKey, models }: { apiKey: string; models: Model[] }) {
  const m = useMessages(connectMessages)
  const { language } = useI18n()
  const [chosen, setChosen] = useState<string>()
  const [testing, setTesting] = useState(false)
  const [results, setResults] = useState<TestResult[]>([])
  const controllerRef = useRef<AbortController | null>(null)
  useEffect(
    () => () => {
      controllerRef.current?.abort()
    },
    [],
  )
  const model =
    models.find((item) => item.id === chosen) ?? models.find((item) => item.default) ?? models[0]

  // probe 发送一个测试请求并记录结果，read 读取成功响应的说明；取消时静默结束，连接失败或返回错误时记录原因并返回 false
  const probe = async (
    request: string,
    path: string,
    init: RequestInit,
    read: (response: Response) => Promise<string>,
    signal: AbortSignal,
  ) => {
    const started = performance.now()
    const finish = (ok: boolean, detail: string) => {
      if (signal.aborted) return false
      const elapsed = Math.round(performance.now() - started)
      setResults((current) => [...current, { request, ok, detail, elapsed }])
      return ok
    }
    try {
      const response = await fetch(appURL(path), { ...init, signal })
      if (!response.ok) {
        const reason = parseError(await response.text()).slice(0, 200)
        return finish(false, `${String(response.status)} ${reason}`.trim())
      }
      return finish(true, await read(response))
    } catch (error) {
      if (signal.aborted) return false
      return finish(
        false,
        error instanceof TypeError ? localizeError('network', error.message) : String(error),
      )
    }
  }

  // run 依次发送两个测试请求，模型列表读取失败或被用户取消时停止
  const run = async () => {
    controllerRef.current?.abort()
    const controller = new AbortController()
    controllerRef.current = controller
    const { signal } = controller
    setTesting(true)
    setResults([])
    const headers = { Authorization: 'Bearer ' + apiKey, 'Content-Type': 'application/json' }
    const listed = await probe(
      'GET /v1/models',
      '/v1/models',
      { headers },
      async (response) => {
        const body = (await response.json()) as { data: unknown[] }
        return fill(m.testModels, { count: body.data.length })
      },
      signal,
    )
    if (listed && model && !signal.aborted) {
      await probe(
        'POST /v1/chat/completions',
        '/v1/chat/completions',
        {
          method: 'POST',
          headers,
          body: JSON.stringify({
            model: model.id,
            messages: [{ role: 'user', content: 'Reply with OK' }],
          }),
        },
        async (response) => {
          const body = (await response.json()) as {
            choices: { message: { content: string | null } }[]
          }
          const text = body.choices[0]?.message.content?.trim() ?? ''
          return text ? fill(m.testReply, { text: text.slice(0, 200) }) : m.testEmptyReply
        },
        signal,
      )
    }
    if (controllerRef.current === controller) {
      controllerRef.current = null
      setTesting(false)
    }
  }

  const cancel = () => {
    controllerRef.current?.abort()
    controllerRef.current = null
    setTesting(false)
  }

  return (
    <section
      aria-labelledby="connection-test"
      className="flex flex-col gap-3 border-t border-border px-5 py-4"
    >
      <div>
        <h3 id="connection-test" className="text-base font-medium">
          {m.test}
        </h3>
        <p className="mt-1 text-xs text-foreground-muted">{m.testHelp}</p>
      </div>
      <div className="flex flex-wrap items-end gap-3">
        {model && (
          <ModelSelect
            id="connection-test-model"
            label={m.testModel}
            value={model.id}
            models={models}
            onChange={setChosen}
          />
        )}
        <Button
          variant="primary"
          loading={testing}
          onClick={() => {
            void run()
          }}
        >
          {m.testRun}
        </Button>
        {testing && (
          <Button variant="secondary" onClick={cancel}>
            {m.testCancel}
          </Button>
        )}
      </div>
      {results.length > 0 && (
        <ul
          aria-live="polite"
          className="flex flex-col divide-y divide-border rounded-md border border-border"
        >
          {results.map((item) => (
            <li
              key={item.request}
              className="grid grid-cols-[auto_minmax(0,1fr)_auto] items-start gap-x-2 gap-y-1 px-3 py-2 sm:grid-cols-[auto_auto_minmax(0,1fr)_auto]"
            >
              {item.ok ? (
                <CircleCheck size={16} aria-hidden className="mt-[2px] text-success" />
              ) : (
                <CircleAlert size={16} aria-hidden className="mt-[2px] text-error" />
              )}
              <code className="font-mono text-xs leading-5 text-foreground-muted">
                {item.request}
              </code>
              <span
                className={
                  'text-sm wrap-anywhere max-sm:col-span-3 max-sm:row-start-2 ' +
                  (item.ok ? 'text-foreground' : 'text-error-text')
                }
              >
                {item.detail}
              </span>
              <span className="text-xs leading-5 text-foreground-muted tabular-nums max-sm:col-start-3 max-sm:row-start-1">
                {formatDuration(item.elapsed, language)}
              </span>
            </li>
          ))}
        </ul>
      )}
    </section>
  )
}

// ClientConfigs 按客户端给出可直接复制的配置，模型取自实时目录中的对话模型，key 取自已保存的 API key，绑定了账号的 key 只列这些账号的模型
function ClientConfigs() {
  const m = useMessages(connectMessages)
  const app = useMessages(appMessages)
  const [params, setParams] = useSearchParams()
  const client = clients.find((item) => item === params.get('client')) ?? 'claude-code'
  const catalog = useModels()
  const config = useConfig()
  const keys = splitApiKeys(config.data?.proxy_api_key ?? '')
  const [choice, setChoice] = useState<{
    model?: string
    fable?: string
    opus?: string
    sonnet?: string
    haiku?: string
    key?: string
  }>({})
  const key = choice.key ?? keys[0] ?? 'gemini-web2api'
  const models = modelsForKey(
    (catalog.data?.models ?? []).filter((model) => !model.tool && !model.hidden),
    parseAccountBindings(config.data?.api_key_accounts ?? '').get(key),
  )
  const choices = clientProtocols[client]
  const protocol =
    choices?.find((item) => item === params.get('protocol')) ?? choices?.[0] ?? 'chat'
  const [shell, setShell] = useState<Shell>(
    navigator.userAgent.includes('Windows') ? 'windows' : 'unix',
  )
  const origin = serviceURL
  const fallback = m.modelPlaceholder
  const defaultModel = (models.find((model) => model.default) ?? models[0])?.id ?? ''
  const smallDefault = (models.find((model) => model.id.includes('flash')) ?? models[0])?.id ?? ''
  const pick = (chosen: string | undefined, preset: string) =>
    (chosen && models.some((item) => item.id === chosen) ? chosen : preset) || fallback
  const model = pick(choice.model, defaultModel)
  const tiers: ClaudeTiers = {
    fable: pick(choice.fable, model),
    opus: pick(choice.opus, model),
    sonnet: pick(choice.sonnet, model),
    haiku: pick(choice.haiku, smallDefault),
  }
  const input: SnippetInput = {
    origin,
    key,
    model,
    smallModel: tiers.haiku,
    tiers,
    models: models.map((item) => ({ id: item.id, name: item.display_name || item.id })),
  }
  const deepLink = (label: string, href: string) => (
    <div className="flex flex-wrap gap-2">
      <Button variant="outline" size="sm" asChild>
        <a href={href} onClick={markEndpointCopied}>
          <ExternalLink size={14} aria-hidden />
          {label}
        </a>
      </Button>
    </div>
  )
  const hasKey = keys.length > 0
  const maskedKey = hasKey ? maskKey(key) : key
  const displayInput: SnippetInput = hasKey ? { ...input, key: maskedKey } : input
  const block = (title: string, render: (source: SnippetInput) => string) => {
    const code = render(input)
    const display = hasKey ? render(displayInput) : undefined
    return (
      <CodeBlock
        title={title}
        code={code}
        {...(display !== undefined && display !== code ? { display } : {})}
        copyLabel={m.copy + ' ' + title}
        copiedLabel={m.copied}
        onCopied={markEndpointCopied}
      />
    )
  }
  const protocolSelect = choices && (
    <div className="flex min-w-0 flex-col gap-1">
      <label htmlFor={'client-protocol-' + client} className="text-xs text-foreground-muted">
        {m.protocol}
      </label>
      <Select<ClientProtocol>
        id={'client-protocol-' + client}
        label={m.protocol}
        value={protocol}
        onValueChange={(next) => {
          setParams(
            (current) => {
              const updated = new URLSearchParams(current)
              updated.set('protocol', next)
              return updated
            },
            { replace: true },
          )
        }}
        options={choices.map((item) => ({ value: item, label: clientProtocolNames[item] }))}
        className="w-full sm:w-[224px]"
      />
    </div>
  )
  const step = (text: string) => <p className="text-sm text-foreground-muted">{text}</p>
  const modelSelect = models.length > 0 && (
    <ModelSelect
      id={'client-model-' + client}
      label={m.model}
      value={model}
      models={models}
      onChange={(next) => {
        setChoice((current) => ({ ...current, model: next }))
      }}
    />
  )
  const shellSelect = (
    <div className="flex min-w-0 flex-col gap-1">
      <span className="text-xs text-foreground-muted">{m.shell}</span>
      <Segmented
        label={m.shell}
        value={shell}
        onValueChange={setShell}
        options={[
          { value: 'unix', label: m.shellUnix },
          { value: 'windows', label: m.shellWindows },
        ]}
      />
    </div>
  )
  const keySelect = keys.length > 1 && (
    <div className="flex min-w-0 flex-col gap-1">
      <label htmlFor="client-key" className="text-xs text-foreground-muted">
        {m.key}
      </label>
      <Select
        id="client-key"
        label={m.key}
        value={key}
        onValueChange={(next) => {
          setChoice((current) => ({ ...current, key: next }))
        }}
        options={keys.map((item) => ({ value: item, label: maskKey(item) }))}
        className="w-full font-mono sm:w-[192px]"
      />
    </div>
  )
  const notes = (
    <>
      {catalog.isError ? (
        <Callout tone="error" role="alert">
          <ClampText className="wrap-anywhere">
            {fill(m.modelsFailed, { message: catalog.error.message })}
          </ClampText>
        </Callout>
      ) : (
        models.length === 0 && <Callout tone="muted">{m.noModels}</Callout>
      )}
      {keys.length === 0 && (
        <p className="text-xs text-foreground-muted">
          {m.keyNone} ·{' '}
          <Link to="/settings/security" className="text-primary hover:underline">
            {m.keyManage}
          </Link>
        </p>
      )}
    </>
  )
  const fields = (rows: (readonly [string, string, (string | undefined)?])[]) => (
    <dl className="overflow-hidden rounded-md border border-border">
      {rows.map(([label, value, display]) => (
        <div
          key={label}
          className="grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3 gap-y-1 border-t border-border py-2 pr-2 pl-4 first:border-t-0 sm:grid-cols-[minmax(200px,max-content)_minmax(0,1fr)_auto]"
        >
          <dt className="text-sm text-foreground-muted max-sm:col-span-2 sm:whitespace-nowrap">
            {label}
          </dt>
          <dd className="min-w-0 font-mono text-sm break-all">{display ?? value}</dd>
          <CopyButton
            value={value}
            label={m.copy + ' ' + label}
            copiedLabel={m.copied}
            onCopied={markEndpointCopied}
          />
        </div>
      ))}
    </dl>
  )
  if (config.isPending || catalog.isPending) {
    return <PagePlaceholder title={m.title} description={m.description} label={app.loading} />
  }
  if (config.isError) {
    return (
      <ErrorState
        title={m.configsFailed}
        error={config.error}
        retryLabel={app.retry}
        onRetry={() => void config.refetch()}
      />
    )
  }
  const terminal = shell === 'windows' ? 'PowerShell' : 'bash / zsh'
  const renderTabBody = () => {
    switch (client) {
      case 'claude-code':
        return (
          <>
            <div className="flex flex-wrap items-start gap-4">
              {modelSelect}
              {keySelect}
              {shellSelect}
            </div>
            {models.length > 0 && (
              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-4">
                {(['fable', 'opus', 'sonnet', 'haiku'] as const).map((tier) => (
                  <ModelSelect
                    key={tier}
                    id={'client-tier-' + tier}
                    label={tier.slice(0, 1).toUpperCase() + tier.slice(1)}
                    value={tiers[tier]}
                    models={models}
                    fullWidth
                    onChange={(next) => {
                      setChoice((current) => ({ ...current, [tier]: next }))
                    }}
                  />
                ))}
              </div>
            )}
            {notes}
            {deepLink(m.importCCSwitch, ccSwitchClaude(input))}
            {step(m.claudeEnv)}
            {block(terminal, (source) => claudeEnv(source, shell))}
            {step(m.claudeSettings)}
            {block(homeFile(shell, '.claude/settings.json'), claudeSettings)}
          </>
        )
      case 'codex':
        return (
          <>
            <div className="flex flex-wrap items-start gap-4">
              {modelSelect}
              {keySelect}
              {shellSelect}
            </div>
            {notes}
            {deepLink(m.importCCSwitch, ccSwitchCodex(input))}
            {step(m.codexConfig)}
            {block(homeFile(shell, '.codex/config.toml'), codexConfig)}
            {step(m.codexEnv)}
            {block(terminal, (source) => codexEnv(source, shell))}
          </>
        )
      case 'opencode':
        return (
          <>
            <div className="flex flex-wrap items-start gap-4">
              {protocolSelect}
              {modelSelect}
              {keySelect}
            </div>
            {notes}
            {deepLink(m.importCCSwitch, ccSwitchOpenCode(input, protocol))}
            {step(m.opencodeConfig)}
            {block(homeFile(shell, '.config/opencode/opencode.json'), (source) =>
              opencodeConfig(source, protocol),
            )}
          </>
        )
      case 'openclaw':
        return (
          <>
            <div className="flex flex-wrap items-start gap-4">
              {protocolSelect}
              {modelSelect}
              {keySelect}
            </div>
            {notes}
            {deepLink(m.importCCSwitch, ccSwitchOpenClaw(input, protocol))}
            {step(m.openclawConfig)}
            {block(homeFile(shell, '.openclaw/openclaw.json'), (source) =>
              openclawConfig(source, protocol),
            )}
          </>
        )
      case 'omp':
        return (
          <>
            <div className="flex flex-wrap items-start gap-4">
              {protocolSelect}
              {modelSelect}
              {keySelect}
              {shellSelect}
            </div>
            {notes}
            {step(m.ompModels)}
            {block(homeFile(shell, '.omp/agent/models.yml'), (source) =>
              ompModels(source, protocol),
            )}
            {step(m.ompRun)}
            {block(terminal, (source) => ompEnv(source, shell))}
          </>
        )
      case 'pi':
        return (
          <>
            <div className="flex flex-wrap items-start gap-4">
              {protocolSelect}
              {modelSelect}
              {keySelect}
              {shellSelect}
            </div>
            {notes}
            {step(m.piConfig)}
            {block(homeFile(shell, '.pi/agent/models.json'), (source) =>
              piConfig(source, protocol),
            )}
            {step(m.piRun)}
            {block(terminal, (source) => piEnv(source, shell))}
          </>
        )
      case 'dsh':
        return (
          <>
            <div className="flex flex-wrap items-start gap-4">
              {protocolSelect}
              {modelSelect}
              {keySelect}
              {shellSelect}
            </div>
            {notes}
            {step(m.dshPatch)}
            {block(homeFile(shell, '.dsh/cordis.patch.yml'), (source) =>
              dshPatch(source, protocol),
            )}
            {step(m.dshRun)}
            {block(terminal, (source) => dshEnv(source, shell))}
          </>
        )
      case 'agy':
        return (
          <>
            <div className="flex flex-wrap items-start gap-4">
              {keySelect}
              {shellSelect}
            </div>
            {notes}
            {step(m.agyConfig)}
            {block(homeFile(shell, '.gemini/antigravity-cli/settings.json'), () => agyConfig())}
            {step(m.agyRun)}
            {block(terminal, (source) => agyEnv(source, shell))}
          </>
        )
      case 'magpie':
        return (
          <>
            {keySelect && <div className="flex flex-wrap items-start gap-4">{keySelect}</div>}
            {notes}
            {deepLink(m.importMagpie, magpieLink(input))}
            {step(m.magpieImport)}
            {block(m.shell, magpieImport)}
            {step(m.magpieManual)}
            {fields([
              ['Name', 'Gemini-Web2API'],
              [m.openai + ' base URL', origin + '/v1'],
              ['OpenAI Responses base URL', origin + '/v1'],
              [m.anthropic + ' base URL', origin],
              [m.gemini + ' base URL', origin + '/v1beta'],
              ['API key', key, hasKey ? maskedKey : undefined],
            ])}
          </>
        )
      case 'cherry-studio':
        return (
          <>
            <div className="flex flex-wrap items-start gap-4">
              {protocolSelect}
              {keySelect}
            </div>
            {notes}
            {step(m.cherrySteps)}
            {fields([
              [m.cherryName, 'Gemini-Web2API'],
              [
                m.cherryEndpoint,
                {
                  chat: m.cherryEndpointChat,
                  responses: m.cherryEndpointResponses,
                  anthropic: m.cherryEndpointAnthropic,
                  gemini: m.cherryEndpointGemini,
                }[protocol],
              ],
              [m.cherryKey, key, hasKey ? maskedKey : undefined],
              [
                protocol === 'anthropic' ? m.cherryAnthropicHost : m.cherryHost,
                cherryHost(origin, protocol),
              ],
            ])}
          </>
        )
      case 'sillytavern':
        return (
          <>
            <div className="flex flex-wrap items-start gap-4">
              {protocolSelect}
              {modelSelect}
              {keySelect}
            </div>
            {notes}
            {protocol === 'gemini' ? (
              <>
                {step(m.tavernGeminiSteps)}
                {fields([
                  [m.tavernApi, m.tavernApiValue],
                  [m.tavernSource, 'Google AI Studio'],
                  [m.tavernProxyUrl, origin],
                  [m.tavernProxyPassword, key, hasKey ? maskedKey : undefined],
                ])}
                {step(m.tavernModelStep)}
                {fields([[m.tavernModelName, model]])}
              </>
            ) : (
              <>
                {step(m.tavernSteps)}
                {fields([
                  [m.tavernApi, m.tavernApiValue],
                  [m.tavernSource, m.tavernSourceValue],
                  [m.tavernUrl, origin + '/v1'],
                  [m.tavernKey, key, hasKey ? maskedKey : undefined],
                  [m.tavernModel, model],
                ])}
              </>
            )}
          </>
        )
      case 'curl':
        return (
          <>
            <div className="flex flex-wrap items-start gap-4">
              {modelSelect}
              {keySelect}
            </div>
            {notes}
            {step(m.curlHint)}
            {block(m.curlOpenai, curlOpenai)}
            {block(m.curlAnthropic, curlAnthropic)}
            {block(m.curlGemini, curlGemini)}
          </>
        )
      case 'agent':
        return (
          <>
            <div className="flex flex-wrap items-start gap-4">
              {modelSelect}
              {keySelect}
            </div>
            {notes}
            {step(m.agentHint)}
            {block(m.agentPrompt, agentPrompt)}
          </>
        )
    }
  }
  return (
    <>
      <Tabs
        value={client}
        onValueChange={(value) => {
          setParams(
            (current) => {
              const next = new URLSearchParams(current)
              next.set('client', value)
              next.delete('protocol')
              return next
            },
            { replace: true },
          )
        }}
        className="flex flex-col gap-4 px-5 py-4"
      >
        <TabsList
          aria-label={m.clientLabel}
          className="flex-wrap gap-y-1 max-sm:grid max-sm:w-full max-sm:grid-cols-2"
        >
          {clients.map((item) => (
            <TabsTrigger key={item} value={item} className="gap-2 max-sm:justify-start">
              <ClientIcon client={item} />
              {item === 'agent' ? m.agentTab : clientNames[item]}
            </TabsTrigger>
          ))}
        </TabsList>
        <TabsContent value={client} className="flex flex-col gap-4">
          {renderTabBody()}
        </TabsContent>
      </Tabs>
      <ConnectionTest apiKey={key} models={models} />
    </>
  )
}

// ConnectPage 是接入页：各协议的接口地址与全部接口、各客户端的现成配置
export function ConnectPage() {
  const m = useMessages(connectMessages)
  return (
    <>
      <PageHeader title={m.title} description={m.description} />
      <Card>
        <CardHeader title={m.endpoints} description={m.endpointsHint} />
        <EndpointList />
      </Card>
      <Card>
        <CardHeader title={m.clients} description={m.clientsHint} />
        <ClientConfigs />
      </Card>
    </>
  )
}
