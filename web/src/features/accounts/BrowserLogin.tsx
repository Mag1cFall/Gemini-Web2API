import type RFB from '@novnc/novnc'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { RefreshCw } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import { Link } from 'react-router'

import { appMessages } from '@/app/messages'
import { Tag } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Callout } from '@/components/ui/callout'
import { Section } from '@/components/ui/page'
import { Loading } from '@/components/ui/states'
import { toast } from '@/components/ui/toast'
import {
  browserLogin,
  type BrowserLoginAvailability,
  browserLoginKey,
  type LoginTarget,
  sessionOwner,
} from '@/features/accounts/browserLoginApi'
import { browserLoginMessages } from '@/features/accounts/browserLoginMessages'
import { accountsMessages } from '@/features/accounts/messages'
import { accountsKey } from '@/features/accounts/queries'
import type { Account } from '@/features/accounts/types'
import { fill, serverText, useMessages } from '@/lib/i18n'
import { useNow } from '@/lib/time'

function nonEmpty(value: string | undefined, fallback: string) {
  return value !== undefined && value !== '' ? value : fallback
}

function withoutActive(current: BrowserLoginAvailability | undefined) {
  if (!current) return current
  const { active, ...rest } = current
  return rest
}

// 只在管理员打开窗口时建立连接。输入由 noVNC 处理，不桥接本机剪贴板。
function RemoteWindow({ id }: { id: string }) {
  const m = useMessages(browserLoginMessages)
  const screen = useRef<HTMLDivElement>(null)
  const [state, setState] = useState<'connecting' | 'connected' | 'disconnected'>('connecting')
  useEffect(() => {
    let disposed = false
    let rfb: RFB | undefined
    const disconnected = () => {
      rfb = undefined
      if (!disposed) setState('disconnected')
    }
    void import('@novnc/novnc')
      .then(({ default: Client }) => {
        if (disposed || !screen.current) return
        rfb = new Client(screen.current, browserLogin.viewURL(id))
        rfb.scaleViewport = true
        rfb.addEventListener('connect', () => {
          if (!disposed) setState('connected')
        })
        rfb.addEventListener('disconnect', disconnected)
      })
      .catch(disconnected)
    return () => {
      disposed = true
      rfb?.disconnect()
    }
  }, [id])
  return (
    <>
      {state !== 'connected' && (
        <p role="status" className="text-sm text-foreground-muted">
          {m[state]}
        </p>
      )}
      <div
        ref={screen}
        hidden={state === 'disconnected'}
        className="aspect-video max-h-[75vh] w-full overflow-hidden rounded-md border border-border bg-hover"
      />
    </>
  )
}

export interface BrowserLoginProps {
  account?: Pick<Account, 'account_id' | 'email'>
  onSuccess?: () => void
  onClose?: () => void
}

export function BrowserLogin({ account, onSuccess, onClose }: BrowserLoginProps) {
  const m = useMessages(browserLoginMessages)
  const app = useMessages(appMessages)
  const accounts = useMessages(accountsMessages)
  const client = useQueryClient()
  const isRelogin = account !== undefined
  const accountLabel = account ? nonEmpty(account.email, account.account_id) : ''
  const [target, setTarget] = useState<LoginTarget>('enterprise')
  const [visible, setVisible] = useState(false)
  const now = useNow(1000)
  const availability = useQuery({
    queryKey: browserLoginKey,
    queryFn: browserLogin.availability,
    gcTime: 0,
    refetchOnMount: 'always',
    retry: false,
  })
  const start = useMutation({
    mutationFn: () =>
      account ? browserLogin.relogin(account.account_id) : browserLogin.start(target),
    onSuccess: (created) => {
      client.setQueryData<BrowserLoginAvailability>(browserLoginKey, (current) =>
        current ? { ...current, active: created } : current,
      )
    },
    onError: () => {
      void client.invalidateQueries({ queryKey: browserLoginKey })
    },
  })
  const action = useMutation({
    mutationFn: async ({ id, kind }: { id: string; kind: 'finish' | 'cancel' }) =>
      kind === 'finish' ? browserLogin.finish(id) : browserLogin.cancel(id),
    onSuccess: (result) => {
      if (result) {
        void client.invalidateQueries({ queryKey: accountsKey })
        toast({
          tone: 'success',
          title: fill(isRelogin ? m.reloginUpdated : m.added, {
            email: result.email || result.account_id,
          }),
        })
      }
      client.setQueryData<BrowserLoginAvailability>(browserLoginKey, withoutActive)
      start.reset()
      setVisible(false)
      if (result) onSuccess?.()
    },
    onError: (error, variables) => {
      if (variables.kind === 'cancel' && browserLogin.expired(error)) {
        client.setQueryData<BrowserLoginAvailability>(browserLoginKey, withoutActive)
        start.reset()
        action.reset()
        setVisible(false)
      }
    },
  })
  const cancelOther = useMutation({
    mutationFn: (id: string) => browserLogin.cancel(id),
    onSuccess: () => {
      client.setQueryData<BrowserLoginAvailability>(browserLoginKey, withoutActive)
      toast({ tone: 'success', title: m.otherCancelled })
      void client.invalidateQueries({ queryKey: browserLoginKey })
    },
    onError: (error) => {
      if (browserLogin.expired(error)) {
        client.setQueryData<BrowserLoginAvailability>(browserLoginKey, withoutActive)
        cancelOther.reset()
        void client.invalidateQueries({ queryKey: browserLoginKey })
      }
    },
  })

  const availabilityActive = availability.data?.active
  const availabilityOwner = sessionOwner(availabilityActive, account?.account_id)
  const serverMatchedSession = availabilityOwner === 'match' ? availabilityActive : undefined
  const startedMatchedSession =
    sessionOwner(start.data, account?.account_id) === 'match' ? start.data : undefined
  const session = startedMatchedSession ?? serverMatchedSession

  const rawOtherSession =
    availabilityOwner && availabilityOwner !== 'match' ? availabilityActive : undefined
  const otherRemaining = rawOtherSession
    ? Math.ceil((Date.parse(rawOtherSession.expires_at) - now.getTime()) / 1000)
    : 0
  const otherSession = otherRemaining > 0 ? rawOtherSession : undefined

  const remaining = session ? Math.ceil((Date.parse(session.expires_at) - now.getTime()) / 1000) : 0
  const status = useQuery({
    queryKey: ['browser-login', session?.id],
    queryFn: ({ signal }) => browserLogin.status(session?.id ?? '', signal),
    enabled: (query) =>
      !!session &&
      remaining > 0 &&
      !action.isPending &&
      !browserLogin.expired(action.error) &&
      !browserLogin.expired(query.state.error),
    retry: false,
    gcTime: 0,
    refetchInterval: 2000,
  })
  const expired =
    !!session &&
    !action.isPending &&
    (remaining <= 0 || browserLogin.expired(status.error) || browserLogin.expired(action.error))
  const active = expired ? undefined : session
  const checking = action.isPending && action.variables.kind === 'finish'
  const state = checking ? 'checking' : (status.data?.state ?? active?.state ?? 'waiting')
  const busy = action.isPending || state === 'checking'
  const mode = active?.mode ?? availability.data?.mode
  const boundEmail = nonEmpty(active?.email, accountLabel)
  const sectionTitle = isRelogin ? m.reloginTitle : m.title
  const sectionDescription = isRelogin ? fill(m.reloginHint, { email: boundEmail }) : m.hint
  const options = [
    { value: 'enterprise', label: 'Gemini Enterprise', host: 'enterprise.gemini.google.com' },
    { value: 'personal', label: m.personal, host: 'gemini.google.com' },
  ] as const

  return (
    <Section
      title={sectionTitle}
      description={sectionDescription}
      actions={
        onClose && !active ? (
          <Button size="sm" variant="ghost" onClick={onClose}>
            {m.closePanel}
          </Button>
        ) : undefined
      }
    >
      {!active && !otherSession && availability.isPending ? (
        <Loading label={sectionTitle} />
      ) : !active && !otherSession && !availability.data?.available ? (
        <>
          <Callout tone="warning">
            {m.unavailable}{' '}
            {availability.data?.reason
              ? serverText(availability.data.reason)
              : availability.error?.message}
          </Callout>
          <div>
            <Button loading={availability.isFetching} onClick={() => void availability.refetch()}>
              {app.retry}
            </Button>
          </div>
        </>
      ) : (
        <>
          {isRelogin ? (
            <div className="flex flex-wrap items-center gap-2 text-sm">
              <span className="text-foreground-muted">{m.reloginAccount}</span>
              <span className="font-medium break-all">{boundEmail}</span>
              {active && (
                <Tag>{active.target === 'enterprise' ? 'Gemini Enterprise' : m.personal}</Tag>
              )}
            </div>
          ) : (
            <div className="flex flex-wrap gap-x-6 gap-y-2">
              {options.map((option) => (
                <label key={option.value} className="flex min-w-0 items-center gap-2 text-sm">
                  <input
                    type="radio"
                    name="browser-login-target"
                    className="size-4 shrink-0 accent-primary"
                    disabled={!!active || !!otherSession || start.isPending}
                    checked={(active?.target ?? target) === option.value}
                    onChange={() => {
                      setTarget(option.value)
                    }}
                  />
                  <span className="min-w-0 font-medium">
                    {option.label}
                    <span className="block text-xs font-normal break-all text-foreground-muted">
                      {option.host}
                    </span>
                  </span>
                </label>
              ))}
            </div>
          )}
          {!active ? (
            <>
              {otherSession && (
                <Callout tone="warning" role="status">
                  <p>
                    {otherSession.account_id
                      ? fill(m.otherAccountBusy, {
                          email: nonEmpty(otherSession.email, otherSession.account_id),
                        })
                      : m.otherNewBusy}
                  </p>
                  <div className="flex flex-wrap gap-2">
                    <Button asChild size="sm" variant="secondary">
                      <Link
                        to={
                          otherSession.account_id
                            ? '/accounts/' +
                              encodeURIComponent(otherSession.account_id) +
                              '#relogin'
                            : '/accounts/import#browser-login'
                        }
                      >
                        {otherSession.account_id ? m.openOtherAccount : m.openAddNew}
                      </Link>
                    </Button>
                    <Button
                      size="sm"
                      variant="secondary"
                      loading={cancelOther.isPending}
                      onClick={() => {
                        cancelOther.mutate(otherSession.id)
                      }}
                    >
                      {m.cancelOther}
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      loading={availability.isFetching}
                      onClick={() => {
                        void availability.refetch()
                      }}
                    >
                      <RefreshCw size={14} aria-hidden />
                      {m.refreshStatus}
                    </Button>
                  </div>
                  {cancelOther.error && !browserLogin.expired(cancelOther.error) && (
                    <p className="text-xs text-error-text">{cancelOther.error.message}</p>
                  )}
                </Callout>
              )}
              {isRelogin && (
                <Callout tone="muted">
                  {fill(m.reloginSameEmailNotice, { email: boundEmail })}
                </Callout>
              )}
              <p className="text-sm text-foreground-muted">
                {mode === 'remote' ? m.remote : m.window}
              </p>
              {session && expired && (
                <Callout tone="warning" role="alert">
                  {action.error?.message ?? m.expired}
                </Callout>
              )}
              {start.error && (
                <Callout tone="error" role="alert">
                  {start.error.message}
                </Callout>
              )}
              <div>
                <Button
                  variant="primary"
                  disabled={!!otherSession || cancelOther.isPending}
                  loading={start.isPending}
                  onClick={() => {
                    action.reset()
                    cancelOther.reset()
                    setVisible(false)
                    start.mutate()
                  }}
                >
                  {isRelogin ? m.reloginStart : m.start}
                </Button>
              </div>
            </>
          ) : (
            <>
              <p className="text-sm">
                {isRelogin
                  ? fill(mode === 'remote' ? m.reloginRemoteSteps : m.reloginSteps, {
                      email: boundEmail,
                    })
                  : mode === 'remote'
                    ? m.remoteSteps
                    : m.steps}
              </p>
              <div className="flex flex-wrap items-center gap-2 text-sm">
                <span role="status">{m[state]}</span>
                <span className="text-xs text-foreground-muted tabular-nums">
                  {fill(m.remaining, { seconds: Math.max(0, remaining) })}
                </span>
                <Button
                  size="sm"
                  variant="ghost"
                  disabled={busy}
                  loading={status.isFetching}
                  onClick={() => {
                    void status.refetch()
                  }}
                >
                  <RefreshCw size={14} aria-hidden />
                  {m.refreshStatus}
                </Button>
              </div>
              {mode === 'remote' && state !== 'closed' && (
                <>
                  <div>
                    <Button
                      aria-expanded={visible}
                      onClick={() => {
                        setVisible(!visible)
                      }}
                    >
                      {visible ? m.hide : m.show}
                    </Button>
                  </div>
                  {visible && (
                    <div inert={state === 'checking'}>
                      <RemoteWindow key={active.id} id={active.id} />
                    </div>
                  )}
                </>
              )}
              {action.error && (
                <Callout tone="error" role="alert">
                  {action.variables.kind === 'finish' && m.failed} {action.error.message}
                </Callout>
              )}
              {status.error && !action.isPending && (
                <Callout tone="warning">{status.error.message}</Callout>
              )}
              <div className="flex flex-wrap gap-2">
                <Button
                  variant="primary"
                  disabled={busy}
                  loading={state === 'checking'}
                  onClick={() => {
                    action.mutate({ kind: 'finish', id: active.id })
                  }}
                >
                  {isRelogin ? m.reloginFinish : m.finish}
                </Button>
                <Button
                  disabled={busy}
                  loading={action.isPending && !checking}
                  onClick={() => {
                    action.mutate({ kind: 'cancel', id: active.id })
                  }}
                >
                  {accounts.cancel}
                </Button>
              </div>
            </>
          )}
        </>
      )}
    </Section>
  )
}
