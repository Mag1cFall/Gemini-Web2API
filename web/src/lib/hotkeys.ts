import { type RefObject, useEffect } from 'react'

import { hasOpenModal } from '@/components/ui/dialog'

// isTyping 判断焦点是否在可输入的元素上
function isTyping(target: EventTarget | null) {
  return (
    target instanceof HTMLElement &&
    (target.isContentEditable || ['INPUT', 'TEXTAREA', 'SELECT'].includes(target.tagName))
  )
}

// useFocusShortcut 在未输入且没有打开模态层时按 / 聚焦指定输入框
export function useFocusShortcut(ref: RefObject<HTMLInputElement | null>) {
  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (
        event.key !== '/' ||
        event.ctrlKey ||
        event.metaKey ||
        event.altKey ||
        hasOpenModal() ||
        isTyping(event.target)
      )
        return
      event.preventDefault()
      ref.current?.focus()
    }
    window.addEventListener('keydown', onKey)
    return () => {
      window.removeEventListener('keydown', onKey)
    }
  }, [ref])
}
