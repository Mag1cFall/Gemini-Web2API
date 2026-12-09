import { Check, Copy } from 'lucide-react'
import { useEffect, useState } from 'react'

import { Button } from '@/components/ui/button'
import { Tooltip } from '@/components/ui/tooltip'

// copyText 把文本写入剪贴板，非安全上下文（如局域网 HTTP）回退到隐藏文本框复制
async function copyText(value: string) {
  if (window.isSecureContext) {
    await navigator.clipboard.writeText(value)
    return
  }
  const area = document.createElement('textarea')
  area.value = value
  area.setAttribute('readonly', '')
  area.style.position = 'fixed'
  area.style.opacity = '0'
  document.body.appendChild(area)
  area.select()
  try {
    // eslint-disable-next-line @typescript-eslint/no-deprecated
    if (!document.execCommand('copy')) throw new Error('copy failed')
  } finally {
    document.body.removeChild(area)
  }
}

// CopyButton 把文本写入剪贴板，成功后图标短暂变为对勾并调用 onCopied
export function CopyButton({
  value,
  label,
  copiedLabel,
  onCopied,
}: {
  value: string
  label: string
  copiedLabel: string
  onCopied?: () => void
}) {
  const [copied, setCopied] = useState(false)
  useEffect(() => {
    if (!copied) return
    const timer = setTimeout(() => {
      setCopied(false)
    }, 1500)
    return () => {
      clearTimeout(timer)
    }
  }, [copied])
  return (
    <Tooltip label={copied ? copiedLabel : label}>
      <Button
        variant="ghost"
        size="icon"
        aria-label={label}
        className="size-control-sm"
        onClick={() => {
          void copyText(value).then(
            () => {
              setCopied(true)
              onCopied?.()
            },
            () => undefined,
          )
        }}
      >
        {copied ? (
          <Check size={16} aria-hidden className="text-success-text" />
        ) : (
          <Copy size={16} aria-hidden />
        )}
      </Button>
    </Tooltip>
  )
}
