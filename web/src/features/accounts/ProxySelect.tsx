import { useState } from 'react'

import { Input } from '@/components/ui/input'
import { Select, type SelectOption } from '@/components/ui/select'
import { accountsMessages } from '@/features/accounts/messages'
import {
  modeCustom,
  modeDirect,
  modePool,
  resolveProxySelectMode,
} from '@/features/accounts/proxySelectMode'
import { useProxies } from '@/features/settings/queries'
import { useMessages } from '@/lib/i18n'

// ProxySelect 是代理下拉选择器：支持代理池默认分配、直连、选择代理池中的某条代理或填写自定义代理
export function ProxySelect({
  id,
  value,
  onChange,
}: {
  id: string
  value: string
  onChange: (next: string) => void
}) {
  const m = useMessages(accountsMessages)
  const proxies = useProxies().data ?? []
  const poolIDs = proxies.map((item) => item.id)
  const [customOpen, setCustomOpen] = useState(false)
  const selected = resolveProxySelectMode(value, poolIDs, customOpen)

  const options: SelectOption<string>[] = [
    { value: modePool, label: m.proxyOptionPool },
    { value: modeDirect, label: m.direct },
    ...proxies.map((item) => ({
      value: item.id,
      label: item.exit_ip ? `${item.url} (${item.exit_ip})` : item.url,
    })),
    { value: modeCustom, label: m.proxyOptionCustom },
  ]

  return (
    <div className="flex flex-col gap-2">
      <Select
        {...(selected === modeCustom ? {} : { id })}
        label={m.proxy}
        className="w-full"
        value={selected}
        options={options}
        onValueChange={(next) => {
          if (next === modePool) {
            setCustomOpen(false)
            onChange('')
          } else if (next === modeDirect) {
            setCustomOpen(false)
            onChange('direct')
          } else if (next === modeCustom) {
            setCustomOpen(true)
            if (value === 'direct' || poolIDs.includes(value)) onChange('')
          } else {
            setCustomOpen(false)
            onChange(next)
          }
        }}
      />
      {selected === modeCustom && (
        <Input
          id={id}
          value={value}
          placeholder="http://127.0.0.1:7890"
          onChange={(event) => {
            onChange(event.target.value)
          }}
        />
      )}
    </div>
  )
}
