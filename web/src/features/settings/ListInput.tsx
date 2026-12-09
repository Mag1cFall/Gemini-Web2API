import { Plus, X } from 'lucide-react'
import { type ReactNode, useEffect, useRef, useState } from 'react'

import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'

// mergePastedLines 拆分多行粘贴文本并按去重规则合并到列表；仅含单行（包括带末尾换行）时返回 null 以保留原生粘贴替换行为
export function mergePastedLines(
  items: readonly string[],
  index: number,
  text: string,
): string[] | null {
  const lines = text
    .split(/\r\n|\r|\n/)
    .map((line) => line.trim())
    .filter((line) => line !== '')
  if (lines.length <= 1) return null
  const current = items[index] ?? ''
  const seen = new Set(items.map((entry) => entry.trim()).filter((entry) => entry !== ''))
  const added: string[] = []
  for (const line of lines) {
    if (!seen.has(line)) {
      seen.add(line)
      added.push(line)
    }
  }
  if (added.length === 0) return []
  return current.trim() === ''
    ? [...items.slice(0, index), ...added, ...items.slice(index + 1)]
    : [...items.slice(0, index + 1), ...added, ...items.slice(index + 1)]
}

// ListInput 把以逗号分隔的配置值编辑为每行一项的列表，可增删行，列表超出 240px 时内部滚动；rowAction 渲染每行末尾的额外按钮，actions 渲染添加按钮旁的按钮
export function ListInput({
  id,
  value,
  itemLabel,
  addLabel,
  removeLabel,
  placeholder = '',
  invalid = false,
  rowAction,
  actions,
  onChange,
}: {
  id: string
  value: string
  itemLabel: string
  addLabel: string
  removeLabel: string
  placeholder?: string
  invalid?: boolean
  rowAction?: (index: number, replace: (value: string) => void) => ReactNode
  actions?: (append: (value: string) => void) => ReactNode
  onChange: (next: string) => void
}) {
  const items = value.split(',')
  const list = useRef<HTMLDivElement>(null)
  const [focusTick, setFocusTick] = useState(0)
  useEffect(() => {
    if (focusTick === 0) return
    const inputs = list.current?.querySelectorAll<HTMLInputElement>('input')
    const last = inputs?.item(inputs.length - 1)
    if (last) {
      last.focus()
      last.scrollIntoView({ block: 'nearest' })
    }
  }, [focusTick, items.length])
  const update = (next: string[]) => {
    onChange(next.join(','))
  }
  return (
    <div className="flex w-full flex-col gap-2">
      <div ref={list} className="flex max-h-[240px] w-full flex-col gap-2 overflow-y-auto p-px">
        {items.map((item, index) => (
          <div key={index} className="flex items-center gap-2">
            <div className="relative flex min-w-0 flex-1 items-center">
              <Input
                id={index === 0 ? id : undefined}
                value={item}
                placeholder={placeholder}
                aria-label={itemLabel + ' ' + String(index + 1)}
                aria-describedby={id + '-error'}
                aria-invalid={invalid || undefined}
                className="pr-8"
                onChange={(event) => {
                  update(items.map((entry, at) => (at === index ? event.target.value : entry)))
                }}
                onPaste={(event) => {
                  const text = event.clipboardData.getData('text')
                  const next = mergePastedLines(items, index, text)
                  if (next === null) return
                  event.preventDefault()
                  if (next.length > 0) update(next)
                }}
              />
              <Button
                variant="ghost"
                size="icon"
                aria-label={removeLabel}
                className="absolute top-1/2 right-1 size-6 -translate-y-1/2"
                disabled={items.length === 1 && item === ''}
                onClick={() => {
                  update(items.filter((_, at) => at !== index))
                }}
              >
                <X size={16} aria-hidden />
              </Button>
            </div>
            {rowAction?.(index, (next) => {
              update(items.map((entry, at) => (at === index ? next : entry)))
            })}
          </div>
        ))}
      </div>
      <div className="-ml-3 flex flex-wrap items-center gap-1">
        <Button
          variant="ghost"
          size="sm"
          onClick={() => {
            setFocusTick((n) => n + 1)
            update([...items, ''])
          }}
        >
          <Plus size={16} aria-hidden />
          {addLabel}
        </Button>
        {actions?.((next) => {
          setFocusTick((n) => n + 1)
          update(items.length === 1 && items[0] === '' ? [next] : [...items, next])
        })}
      </div>
    </div>
  )
}
