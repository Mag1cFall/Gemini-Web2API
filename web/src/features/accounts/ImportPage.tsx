import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { LoaderCircle } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import { useLocation } from 'react-router'

import { appMessages } from '@/app/messages'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Callout } from '@/components/ui/callout'
import { CopyButton } from '@/components/ui/copy-button'
import { Field } from '@/components/ui/field'
import { Input, Textarea } from '@/components/ui/input'
import { PageHeader, Section } from '@/components/ui/page'
import { ErrorState, Loading } from '@/components/ui/states'
import { toast } from '@/components/ui/toast'
import { DisabledHint, Tooltip } from '@/components/ui/tooltip'
import { AccountTasks } from '@/features/accounts/AccountTasks'
import { BrowserLogin } from '@/features/accounts/BrowserLogin'
import { CookieStatusChips } from '@/features/accounts/CookieStatusChips'
import { importMessages } from '@/features/accounts/messages'
import { ProxySelect } from '@/features/accounts/ProxySelect'
import { chromeProfilesKey, tasksKey } from '@/features/accounts/queries'
import { SelectAllCheckbox } from '@/features/accounts/SelectAllCheckbox'
import type {
  BrowserDiscovery,
  ChromeProfiles,
  CookieAccount,
  CookieDiscovery,
  PairingToken,
} from '@/features/accounts/types'
import { api, cliCommand, serviceURL } from '@/lib/api'
import { formatDateTime } from '@/lib/format'
import { fill, useI18n, useMessages } from '@/lib/i18n'
import { useNow } from '@/lib/time'

// ChromeImport 是从本机 Chrome Profile 导入，已导入的 Profile 可再次导入以更新登录
function ChromeImport() {
  const m = useMessages(importMessages)
  const app = useMessages(appMessages)
  const client = useQueryClient()
  const [selected, setSelected] = useState<string[]>([])
  const [proxy, setProxy] = useState('')
  const profiles = useQuery({
    queryKey: chromeProfilesKey,
    queryFn: () => api<ChromeProfiles>('/api/accounts/import/chrome'),
  })
  const run = useMutation({
    mutationFn: () =>
      api('/api/accounts/import/chrome', { method: 'POST', json: { emails: selected, proxy } }),
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: tasksKey })
      toast({ tone: 'success', title: m.importStarted })
      setSelected([])
    },
    onError: (error) => {
      toast({
        tone: 'error',
        title: fill(app.actionFailed, { action: m.chromeTitle }),
        detail: error.message,
      })
    },
  })
  if (profiles.isPending) return <Loading label={m.chromeTitle} />
  if (profiles.isError) {
    return (
      <ErrorState
        title={m.chromeTitle}
        error={profiles.error}
        retryLabel={app.retry}
        onRetry={() => void profiles.refetch()}
      />
    )
  }
  if (profiles.data.supported === false) {
    return (
      <Section title={m.chromeTitle}>
        <p className="text-sm text-foreground-muted">{m.chromeUnsupported}</p>
      </Section>
    )
  }
  const items = profiles.data.profiles
  const importable = items.filter((profile) => profile.importable).map((profile) => profile.email)
  const selectedImportable = importable.filter((email) => selected.includes(email)).length
  const toggle = (email: string) => {
    setSelected((current) =>
      current.includes(email) ? current.filter((item) => item !== email) : [...current, email],
    )
  }
  return (
    <Section title={m.chromeTitle} description={m.chromeHint}>
      {items.length === 0 ? (
        <p className="text-sm text-foreground-muted">{m.noProfiles}</p>
      ) : (
        <div className="-mx-5 -mt-4 border-b border-border">
          <label className="flex cursor-pointer items-center gap-3 border-b border-border px-5 py-3 text-sm text-foreground-muted hover:bg-hover has-disabled:cursor-default has-disabled:opacity-70">
            <SelectAllCheckbox
              selected={selectedImportable}
              total={importable.length}
              onToggle={(checked) => {
                setSelected(checked ? importable : [])
              }}
            />
            {m.selectAllProfiles}
          </label>
          <ul className="flex max-h-[360px] flex-col divide-y divide-border overflow-y-auto">
            {items.map((profile) => (
              <li key={profile.profile + '/' + profile.email}>
                <label className="flex cursor-pointer items-center gap-3 px-5 py-3 hover:bg-hover has-disabled:cursor-default has-disabled:opacity-70">
                  <input
                    type="checkbox"
                    className="size-4 accent-primary"
                    checked={selected.includes(profile.email)}
                    disabled={!profile.importable}
                    onChange={() => {
                      toggle(profile.email)
                    }}
                  />
                  <span className="flex min-w-0 flex-1 flex-col">
                    <Tooltip
                      overflow
                      label={profile.email || profile.display_name || profile.profile}
                    >
                      <span className="truncate text-base font-medium">
                        {profile.email || profile.display_name || profile.profile}
                      </span>
                    </Tooltip>
                    <Tooltip
                      overflow
                      label={[profile.display_name, profile.profile].filter(Boolean).join(' · ')}
                    >
                      <span className="truncate text-xs text-foreground-muted">
                        {[profile.display_name, profile.profile].filter(Boolean).join(' · ')}
                      </span>
                    </Tooltip>
                  </span>
                  {!profile.importable ? (
                    <Badge tone="warning">
                      {profile.reason === 'read_failed'
                        ? m.readFailed
                        : profile.reason === 'needs_reauth'
                          ? m.needsReauth
                          : m.notSignedIn}
                    </Badge>
                  ) : profile.imported ? (
                    <Badge tone="neutral">{m.imported}</Badge>
                  ) : null}
                </label>
              </li>
            ))}
          </ul>
        </div>
      )}
      <Field id="chrome-proxy" label={m.proxy} description={m.proxyHint}>
        <ProxySelect id="chrome-proxy" value={proxy} onChange={setProxy} />
      </Field>
      <div>
        <DisabledHint reason={selected.length === 0 ? m.selectFirst : ''}>
          <Button
            disabled={selected.length === 0}
            loading={run.isPending}
            onClick={() => {
              run.mutate()
            }}
          >
            {m.importSelected}
          </Button>
        </DisabledHint>
      </div>
    </Section>
  )
}

// DiscoveredAccountList 是浏览器导入与 Cookie 导入共用的限高账号多选列表
function DiscoveredAccountList({
  accounts,
  flipped,
  onToggle,
}: {
  accounts: CookieAccount[]
  flipped: ReadonlySet<number>
  onToggle: (authUser: number) => void
}) {
  const m = useMessages(importMessages)
  return (
    <fieldset className="flex flex-col">
      <legend className="mb-2 text-sm font-medium">{m.accountsFound}</legend>
      <ul className="flex max-h-[260px] flex-col divide-y divide-border overflow-y-auto rounded-md border border-border">
        {accounts.map((account) => (
          <li key={account.auth_user}>
            <label className="flex cursor-pointer items-center gap-3 px-3 py-2 hover:bg-hover">
              <input
                type="checkbox"
                className="size-4 accent-primary"
                checked={account.imported === flipped.has(account.auth_user)}
                onChange={() => {
                  onToggle(account.auth_user)
                }}
              />
              <Tooltip overflow label={account.email}>
                <span className="min-w-0 flex-1 truncate text-base">{account.email}</span>
              </Tooltip>
              {account.imported && <Badge tone="neutral">{m.imported}</Badge>}
            </label>
          </li>
        ))}
      </ul>
    </fieldset>
  )
}

// BrowserSnapshot 保存一次指纹浏览器识别对应的地址、代理与账号列表，提交时原样使用这份结果
interface BrowserSnapshot {
  address: string
  proxy: string
  data: BrowserDiscovery
}

// BrowserImport 是从开启远程调试端口的指纹浏览器（Chromium CDP 或 Firefox WebDriver BiDi）导入
function BrowserImport() {
  const m = useMessages(importMessages)
  const app = useMessages(appMessages)
  const client = useQueryClient()
  const [address, setAddress] = useState('')
  const [proxy, setProxy] = useState('')
  const [discovered, setDiscovered] = useState<BrowserSnapshot | undefined>(undefined)
  const [discovering, setDiscovering] = useState(false)
  const [discoverError, setDiscoverError] = useState('')
  const [flipped, setFlipped] = useState<ReadonlySet<number>>(new Set())
  const discoverSeq = useRef(0)
  const discoverAbort = useRef<AbortController | null>(null)
  useEffect(
    () => () => {
      discoverSeq.current += 1
      discoverAbort.current?.abort()
    },
    [],
  )
  const addresses = useQuery({
    queryKey: ['browser-debug-addresses'],
    queryFn: async () =>
      (await api<{ addresses: string[] }>('/api/accounts/import/browser/addresses')).addresses,
    retry: false,
  })
  // invalidateDiscovery 使旧识别请求与结果立即失效，避免乱序返回覆盖当前输入
  const invalidateDiscovery = () => {
    discoverSeq.current += 1
    discoverAbort.current?.abort()
    discoverAbort.current = null
    setDiscovering(false)
    setDiscoverError('')
    setDiscovered(undefined)
    setFlipped(new Set())
  }
  // startDiscover 按当前地址与代理发起识别，只有最新一次请求的结果会被接受
  const startDiscover = (rawAddress: string, rawProxy: string) => {
    const target = rawAddress.trim()
    invalidateDiscovery()
    if (target === '') return
    const seq = discoverSeq.current
    const controller = new AbortController()
    discoverAbort.current = controller
    setDiscovering(true)
    void api<BrowserDiscovery>('/api/accounts/import/browser/discover', {
      method: 'POST',
      json: { address: target, proxy: rawProxy },
      signal: controller.signal,
    }).then(
      (data) => {
        if (discoverSeq.current !== seq) return
        discoverAbort.current = null
        setDiscovering(false)
        setDiscovered({ address: target, proxy: rawProxy, data })
        setFlipped(new Set())
      },
      (error: unknown) => {
        if (discoverSeq.current !== seq) return
        discoverAbort.current = null
        setDiscovering(false)
        setDiscoverError(error instanceof Error ? error.message : String(error))
      },
    )
  }
  const found = discovered?.data.accounts ?? []
  const checked = (account: CookieAccount) => account.imported === flipped.has(account.auth_user)
  const selected = found.filter(checked)
  const run = useMutation({
    mutationFn: (payload: {
      snapshot: BrowserSnapshot
      accounts: { email: string; auth_user: number }[]
    }) =>
      api('/api/accounts/import/browser', {
        method: 'POST',
        json: {
          address: payload.snapshot.address,
          token: payload.snapshot.data.token,
          proxy: payload.snapshot.proxy,
          accounts: payload.accounts,
        },
      }),
    onSuccess: (_data, payload) => {
      void client.invalidateQueries({ queryKey: tasksKey })
      toast({ tone: 'success', title: m.importStarted })
      setDiscovered((current) => (current === payload.snapshot ? undefined : current))
      setFlipped(new Set())
    },
    onError: (error) => {
      toast({
        tone: 'error',
        title: fill(app.actionFailed, { action: m.browserTitle }),
        detail: error.message,
      })
    },
  })
  const detected = addresses.data ?? []
  return (
    <Section title={m.browserTitle} description={m.browserHint}>
      <Callout tone="muted">{m.cookieRotationNotice}</Callout>
      <div className="flex flex-col gap-2">
        <div className="flex items-center justify-between gap-2">
          <span className="text-xs font-medium text-foreground-muted">{m.browserDetected}</span>
          <Button
            size="sm"
            variant="secondary"
            loading={addresses.isFetching}
            onClick={() => {
              void addresses.refetch()
            }}
          >
            {m.browserScan}
          </Button>
        </div>
        {detected.length === 0 ? (
          <p className="text-xs text-foreground-muted">{m.browserNoneDetected}</p>
        ) : (
          <div className="flex max-h-[84px] flex-wrap gap-2 overflow-y-auto">
            {detected.map((item) => (
              <Button
                key={item}
                size="sm"
                variant={address.trim() === item ? 'primary' : 'secondary'}
                onClick={() => {
                  setAddress(item)
                  startDiscover(item, proxy)
                }}
              >
                {item}
              </Button>
            ))}
          </div>
        )}
      </div>
      <Field id="browser-address" label={m.browserAddress} description={m.browserAddressHint}>
        <div className="flex items-center gap-2">
          <Input
            id="browser-address"
            value={address}
            placeholder="127.0.0.1:9222"
            onChange={(event) => {
              setAddress(event.target.value)
              invalidateDiscovery()
            }}
          />
          <Button
            variant="secondary"
            disabled={address.trim() === ''}
            loading={discovering}
            onClick={() => {
              startDiscover(address, proxy)
            }}
          >
            {m.browserDiscover}
          </Button>
        </div>
      </Field>
      {discovering && (
        <p role="status" className="flex items-center gap-2 text-sm text-foreground-muted">
          <LoaderCircle size={14} aria-hidden className="animate-spin" />
          {m.discovering}
        </p>
      )}
      {discoverError !== '' && (
        <Callout tone="error" role="alert">
          {discoverError}
        </Callout>
      )}
      {discovered && (
        <div className="flex flex-col gap-3">
          {discovered.data.product && (
            <div className="flex items-center gap-2 text-xs text-foreground-muted">
              <span>{m.browserProduct}</span>
              <Badge tone="neutral">{discovered.data.product}</Badge>
            </div>
          )}
          {discovered.data.device_bound && <Callout tone="warning">{m.deviceBoundNotice}</Callout>}
          {found.length > 0 && (
            <DiscoveredAccountList
              accounts={found}
              flipped={flipped}
              onToggle={(authUser) => {
                const next = new Set(flipped)
                if (!next.delete(authUser)) next.add(authUser)
                setFlipped(next)
              }}
            />
          )}
        </div>
      )}
      <Field id="browser-proxy" label={m.proxy} description={m.proxyHint}>
        <ProxySelect
          id="browser-proxy"
          value={proxy}
          onChange={(next) => {
            setProxy(next)
            invalidateDiscovery()
          }}
        />
      </Field>
      <div>
        <DisabledHint reason={selected.length === 0 ? m.selectFirst : ''}>
          <Button
            disabled={!discovered || selected.length === 0}
            loading={run.isPending}
            onClick={() => {
              if (!discovered) return
              run.mutate({
                snapshot: discovered,
                accounts: selected.map(({ email, auth_user }) => ({ email, auth_user })),
              })
            }}
          >
            {m.importSelected}
          </Button>
        </DisabledHint>
      </div>
    </Section>
  )
}

// discoverDelay 是输入停止后开始识别 Cookie 账号的等待毫秒数
const discoverDelay = 600

// CookieImport 是从 Cookie 导入：粘贴后自动识别其中登录的账号，选中的账号在后台导入，输入变化后旧的识别结果立即失效
function CookieImport() {
  const m = useMessages(importMessages)
  const app = useMessages(appMessages)
  const client = useQueryClient()
  const [cookies, setCookies] = useState('')
  const [proxy, setProxy] = useState('')
  const [input, setInput] = useState({ cookies: '', proxy: '' })
  const [flipped, setFlipped] = useState<ReadonlySet<number>>(new Set())
  const fileInput = useRef<HTMLInputElement>(null)
  const load = (file: File | undefined) => {
    if (!file) return
    void file.text().then((text) => {
      setCookies(text)
      setFlipped(new Set())
    })
  }
  useEffect(() => {
    const timer = setTimeout(() => {
      setInput({ cookies: cookies.trim(), proxy })
    }, discoverDelay)
    return () => {
      clearTimeout(timer)
    }
  }, [cookies, proxy])
  const discover = useQuery({
    queryKey: ['cookie-accounts', input],
    queryFn: ({ signal }) =>
      api<CookieDiscovery>('/api/accounts/import/cookie/discover', {
        method: 'POST',
        json: input,
        signal,
      }),
    enabled: input.cookies !== '',
    retry: false,
    staleTime: Infinity,
    gcTime: 0,
  })
  const current = input.cookies !== '' && input.cookies === cookies.trim() && input.proxy === proxy
  const found = current ? (discover.data?.accounts ?? []) : []
  const deviceBound =
    /\b__Secure-1PSIDRTS\b/.test(cookies) || (current && Boolean(discover.data?.device_bound))
  const checked = (account: CookieAccount) => account.imported === flipped.has(account.auth_user)
  const selected = found.filter(checked)
  const run = useMutation({
    mutationFn: () =>
      api('/api/accounts/import/cookie', {
        method: 'POST',
        json: {
          ...input,
          accounts: selected.map(({ email, auth_user }) => ({ email, auth_user })),
        },
      }),
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: tasksKey })
      toast({ tone: 'success', title: m.importStarted })
      setCookies('')
      setInput({ cookies: '', proxy })
      setFlipped(new Set())
    },
    onError: (error) => {
      toast({
        tone: 'error',
        title: fill(app.actionFailed, { action: m.cookieTitle }),
        detail: error.message,
      })
    },
  })
  return (
    <Section title={m.cookieTitle} description={m.cookieHint}>
      <Callout tone="muted">{m.cookieRotationNotice}</Callout>
      <Field id="cookie-value" label={m.cookieValue}>
        <Textarea
          id="cookie-value"
          rows={5}
          value={cookies}
          onChange={(event) => {
            setCookies(event.target.value)
            setFlipped(new Set())
          }}
          onDragOver={(event) => {
            event.preventDefault()
          }}
          onDrop={(event) => {
            event.preventDefault()
            load(event.dataTransfer.files[0])
          }}
        />
      </Field>
      <div className="flex flex-wrap items-center gap-2">
        <input
          ref={fileInput}
          type="file"
          accept=".txt,.json,text/plain,application/json"
          className="hidden"
          onChange={(event) => {
            load(event.target.files?.[0])
            event.target.value = ''
          }}
        />
        <Button variant="outline" size="sm" onClick={() => fileInput.current?.click()}>
          {m.cookieFile}
        </Button>
        {cookies.trim() === '' ? (
          <span className="text-xs text-foreground-muted">{m.cookieFileHint}</span>
        ) : (
          <CookieStatusChips cookies={cookies} />
        )}
      </div>
      {deviceBound && <Callout tone="warning">{m.deviceBoundNotice}</Callout>}
      {discover.isFetching && (
        <p role="status" className="flex items-center gap-2 text-sm text-foreground-muted">
          <LoaderCircle size={14} aria-hidden className="animate-spin" />
          {m.discovering}
        </p>
      )}
      {discover.isError && current && (
        <Callout tone="error" role="alert">
          {discover.error.message}
        </Callout>
      )}
      {found.length > 0 && (
        <DiscoveredAccountList
          accounts={found}
          flipped={flipped}
          onToggle={(authUser) => {
            const next = new Set(flipped)
            if (!next.delete(authUser)) next.add(authUser)
            setFlipped(next)
          }}
        />
      )}
      <Field id="cookie-proxy" label={m.proxy} description={m.proxyHint}>
        <ProxySelect id="cookie-proxy" value={proxy} onChange={setProxy} />
      </Field>
      <div>
        <DisabledHint reason={selected.length === 0 ? m.selectFirst : ''}>
          <Button
            disabled={selected.length === 0}
            loading={run.isPending}
            onClick={() => {
              run.mutate()
            }}
          >
            {m.importSelected}
          </Button>
        </DisabledHint>
      </div>
    </Section>
  )
}

// pairingCommand 是在登录了 Chrome 的电脑上上传账号的命令
const pairingCommand = cliCommand + ' setup --remote ' + serviceURL

// pairingInsecure 表示当前页面经 HTTP 访问非本机地址，setup --remote 不接受这种地址
const pairingInsecure =
  window.location.protocol !== 'https:' &&
  !['localhost', '[::1]'].includes(window.location.hostname) &&
  !/^127\.\d+\.\d+\.\d+$/.test(window.location.hostname)

// countdown 把剩余毫秒显示为 分:秒
function countdown(ms: number) {
  const seconds = Math.ceil(ms / 1000)
  return String(Math.floor(seconds / 60)) + ':' + String(seconds % 60).padStart(2, '0')
}

// pairingKey 是本标签页保存最近生成的配对令牌的键，刷新页面后令牌与剩余有效时间仍显示
const pairingKey = 'gemini-web2api.pairing'

// savedPairing 读取本标签页保存的配对令牌
function savedPairing(): PairingToken | undefined {
  try {
    const saved = sessionStorage.getItem(pairingKey)
    return saved ? (JSON.parse(saved) as PairingToken) : undefined
  } catch {
    return undefined
  }
}

// RemotePairing 生成配对令牌并给出 setup --remote 命令，令牌保存在本标签页直到过期
function RemotePairing() {
  const m = useMessages(importMessages)
  const app = useMessages(appMessages)
  const { language } = useI18n()
  const now = useNow(1000)
  const [pairing, setPairing] = useState(savedPairing)
  const create = useMutation({
    mutationFn: () => api<PairingToken>('/api/pairing', { method: 'POST' }),
    onSuccess: (token) => {
      setPairing(token)
      try {
        sessionStorage.setItem(pairingKey, JSON.stringify(token))
      } catch {
        // 会话存储不可用时只在本次页面显示
      }
    },
    onError: (error) => {
      toast({
        tone: 'error',
        title: fill(app.actionFailed, { action: m.createPairing }),
        detail: error.message,
      })
    },
  })
  const remaining = pairing ? new Date(pairing.expires_at).getTime() - now.getTime() : 0
  return (
    <Section title={m.pairingTitle} description={m.pairingHint}>
      {pairingInsecure && <Callout tone="warning">{m.pairingInsecure}</Callout>}
      {pairing && remaining <= 0 && <Callout tone="warning">{m.pairingExpired}</Callout>}
      {pairing && remaining > 0 && (
        <div className="flex flex-col gap-3">
          {[
            { label: m.pairingCommand, value: pairingCommand },
            { label: m.pairingToken, value: pairing.token },
          ].map((item) => (
            <div key={item.label} className="flex flex-col gap-1">
              <span className="text-xs font-medium text-foreground-muted">{item.label}</span>
              <div className="flex items-center gap-2 rounded-md border border-border bg-surface py-[6px] pr-[6px] pl-3">
                <code className="min-w-0 flex-1 overflow-x-auto font-mono whitespace-nowrap select-all">
                  {item.value}
                </code>
                <CopyButton value={item.value} label={m.copy} copiedLabel={m.copied} />
              </div>
            </div>
          ))}
          <p className="text-xs text-foreground-muted">
            {fill(m.pairingExpires, {
              time: formatDateTime(new Date(pairing.expires_at), now, language),
              remaining: countdown(remaining),
            })}
          </p>
        </div>
      )}
      <div>
        <Button
          variant={pairing && remaining > 0 ? 'secondary' : 'primary'}
          loading={create.isPending}
          onClick={() => {
            create.mutate()
          }}
        >
          {m.createPairing}
        </Button>
      </div>
    </Section>
  )
}

// ImportPage 是导入账号页：浏览器登录、Chrome Profile、指纹浏览器、Cookie 与远程配对
export function ImportPage() {
  const m = useMessages(importMessages)
  const { hash } = useLocation()
  const browserLoginRef = useRef<HTMLDivElement>(null)
  useEffect(() => {
    if (hash !== '#browser-login') return
    browserLoginRef.current?.scrollIntoView({ behavior: 'smooth', block: 'start' })
  }, [hash])
  return (
    <>
      <PageHeader title={m.title} description={m.description} />
      <AccountTasks />
      <div className="flex w-full flex-col gap-3">
        <div id="browser-login" ref={browserLoginRef} className="scroll-mt-4">
          <BrowserLogin />
        </div>
        <ChromeImport />
        <BrowserImport />
        <CookieImport />
        <RemotePairing />
      </div>
    </>
  )
}
