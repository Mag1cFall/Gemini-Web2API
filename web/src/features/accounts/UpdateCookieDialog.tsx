import { useMutation, useQueryClient } from '@tanstack/react-query'
import { useEffect, useRef, useState } from 'react'

import { appMessages } from '@/app/messages'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Field } from '@/components/ui/field'
import { Textarea } from '@/components/ui/input'
import { toast } from '@/components/ui/toast'
import { CookieStatusChips } from '@/features/accounts/CookieStatusChips'
import { accountsMessages, importMessages } from '@/features/accounts/messages'
import { accountsKey } from '@/features/accounts/queries'
import type { Account } from '@/features/accounts/types'
import { api } from '@/lib/api'
import { fill, useMessages } from '@/lib/i18n'

// UpdateCookieDialog 为失效账号提供就地粘贴新 Cookie 更新的对话框，沿用该账号原有代理与设置
export function UpdateCookieDialog({
  account,
  onClose,
}: {
  account: Account
  onClose: () => void
}) {
  const m = useMessages(accountsMessages)
  const im = useMessages(importMessages)
  const app = useMessages(appMessages)
  const client = useQueryClient()
  const [cookies, setCookies] = useState('')
  const abortRef = useRef<AbortController | null>(null)
  useEffect(
    () => () => {
      abortRef.current?.abort()
    },
    [],
  )
  const update = useMutation({
    mutationFn: () => {
      abortRef.current?.abort()
      const controller = new AbortController()
      abortRef.current = controller
      return api('/api/accounts/' + encodeURIComponent(account.account_id) + '/cookie', {
        method: 'POST',
        json: { cookies: cookies.trim() },
        signal: controller.signal,
      }).then(() => controller.signal.aborted)
    },
    onSuccess: (aborted) => {
      void client.invalidateQueries({ queryKey: accountsKey })
      if (aborted) return
      toast({ tone: 'success', title: m.cookieUpdated })
      onClose()
    },
    onError: (error) => {
      if (abortRef.current?.signal.aborted) return
      toast({
        tone: 'error',
        title: fill(app.actionFailed, { action: m.updateCookie }),
        detail: error.message,
      })
    },
  })
  const label = account.email ?? account.account_id
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open && !update.isPending) onClose()
      }}
    >
      <DialogContent
        title={fill(m.updateCookieTitle, { id: label })}
        closeLabel={m.cancel}
        footer={
          <>
            <Button variant="secondary" disabled={update.isPending} onClick={onClose}>
              {m.cancel}
            </Button>
            <Button
              disabled={cookies.trim() === ''}
              loading={update.isPending}
              onClick={() => {
                update.mutate()
              }}
            >
              {m.save}
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-3">
          <Field id="update-cookie-value" label={im.cookieValue} description={m.updateCookieHint}>
            <Textarea
              id="update-cookie-value"
              rows={5}
              value={cookies}
              onChange={(event) => {
                setCookies(event.target.value)
              }}
            />
          </Field>
          {cookies.trim() !== '' && (
            <div className="flex flex-wrap items-center gap-2">
              <CookieStatusChips cookies={cookies} />
            </div>
          )}
        </div>
      </DialogContent>
    </Dialog>
  )
}
