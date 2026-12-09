import type { ReactNode } from 'react'

import { CopyButton } from '@/components/ui/copy-button'

// CodeBlock 是带文件名与复制按钮的代码片段，长行横向滚动，display 存在时用于界面脱敏展示而复制仍使用原文 code，复制成功后调用 onCopied
export function CodeBlock({
  code,
  display,
  title,
  copyLabel,
  copiedLabel,
  onCopied,
}: {
  code: string
  display?: string
  title: ReactNode
  copyLabel: string
  copiedLabel: string
  onCopied?: () => void
}) {
  return (
    <figure className="flex min-w-0 flex-col overflow-hidden rounded-md border border-border">
      <figcaption className="flex h-control items-center justify-between gap-3 border-b border-border bg-muted pr-1 pl-4 text-xs text-foreground-muted">
        <span className="min-w-0 truncate font-mono">{title}</span>
        <CopyButton
          value={code}
          label={copyLabel}
          copiedLabel={copiedLabel}
          {...(onCopied ? { onCopied } : {})}
        />
      </figcaption>
      <pre className="overflow-x-auto bg-surface px-4 py-3 font-mono text-xs leading-[20px] whitespace-pre select-text">
        {display ?? code}
      </pre>
    </figure>
  )
}
