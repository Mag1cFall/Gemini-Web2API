import { Search } from 'lucide-react'
import { type ComponentProps, useRef } from 'react'
import { twMerge } from 'tailwind-merge'

import { Input } from '@/components/ui/input'
import { useFocusShortcut } from '@/lib/hotkeys'

// SearchInput 是带放大镜的搜索框，按 / 聚焦，按 Esc 清空并失焦
export function SearchInput({ className, onKeyDown, ...props }: ComponentProps<'input'>) {
  const ref = useRef<HTMLInputElement>(null)
  useFocusShortcut(ref)
  return (
    <div className={twMerge('relative min-w-0', className)}>
      <Search
        size={16}
        aria-hidden
        className="pointer-events-none absolute top-1/2 left-3 -translate-y-1/2 text-foreground-muted"
      />
      <Input
        ref={ref}
        type="search"
        className="pr-8 pl-8"
        onKeyDown={(event) => {
          onKeyDown?.(event)
          if (event.defaultPrevented || event.key !== 'Escape' || event.nativeEvent.isComposing)
            return
          event.preventDefault()
          const node = event.currentTarget
          if (node.value !== '') {
            const desc = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')
            const setter = desc
              ? (Reflect.get(desc, 'set') as
                  ((this: HTMLInputElement, value: string) => void) | undefined)
              : undefined
            setter?.call(node, '')
            node.dispatchEvent(new Event('input', { bubbles: true }))
          }
          node.blur()
        }}
        {...props}
      />
      <kbd
        aria-hidden
        className="pointer-events-none absolute top-1/2 right-2 -translate-y-1/2 rounded-sm border border-border px-1 font-mono text-xs text-foreground-subtle pointer-coarse:hidden"
      >
        /
      </kbd>
    </div>
  )
}
