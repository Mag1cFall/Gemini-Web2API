import MarkdownIt from 'markdown-it'

// markdown 渲染回复正文，关闭原始 HTML，链接在新标签页打开
const markdown = new MarkdownIt({ html: false, linkify: true, breaks: true })

// renderLink 是 markdown-it 原有的链接开始标签渲染
const renderLink =
  markdown.renderer.rules.link_open ??
  ((tokens, index, options, _env, self) => self.renderToken(tokens, index, options))

markdown.renderer.rules.link_open = (tokens, index, options, env, self) => {
  tokens[index]?.attrSet('target', '_blank')
  tokens[index]?.attrSet('rel', 'noreferrer')
  return renderLink(tokens, index, options, env, self)
}

// renderMarkdown 把回复正文渲染为 HTML
export function renderMarkdown(text: string) {
  return markdown.render(text)
}

// MarkdownStream 保存流式 Markdown 增量切分状态：committed 为已完成不再重解析的块，committedOffset 为其后待解析后缀起点
interface MarkdownStream {
  text: string
  committed: readonly string[]
  committedOffset: number
  blocks: readonly string[]
}

// emptyMarkdownStream 是空的增量切分状态
export const emptyMarkdownStream: MarkdownStream = {
  text: '',
  committed: [],
  committedOffset: 0,
  blocks: [],
}

// lineOffset 返回 text 中第 lineIndex 行的起始字符偏移（从 0 起）
function lineOffset(text: string, lineIndex: number): number {
  let pos = 0
  for (let line = 0; line < lineIndex && pos < text.length; line++) {
    const nl = text.indexOf('\n', pos)
    if (nl === -1) return text.length
    pos = nl + 1
  }
  return pos
}

// parseTopLevelSpans 解析一段 Markdown 的顶层块及其在 lines 中的起止行号
function parseTopLevelSpans(text: string) {
  const lines = text.split('\n')
  const tokens = markdown.parse(text, {})
  const spans: { start: number; end: number; slice: string }[] = []
  for (const token of tokens) {
    if (token.level !== 0 || !token.map) continue
    const [start, end] = token.map
    if (start >= end) continue
    const slice = lines.slice(start, end).join('\n').trimEnd()
    if (slice.trim() !== '') spans.push({ start, end, slice })
  }
  return spans
}

// splitMarkdownBlocks 按 markdown-it 解析器给出的顶层块边界切分正文，带空行的列表、引用与围栏代码块保持完整
export function splitMarkdownBlocks(text: string): string[] {
  if (!text) return []
  const spans = parseTopLevelSpans(text)
  return spans.length > 0 ? spans.map((span) => span.slice) : [text]
}

// advanceMarkdownBlocks 流式追加正文时只从上一个完整块开始解析，已完成的块不再调用 markdown.parse
export function advanceMarkdownBlocks(prev: MarkdownStream, text: string): MarkdownStream {
  if (!text) return emptyMarkdownStream
  if (text === prev.text) return prev
  const incremental = prev.text !== '' && text.startsWith(prev.text)
  const committed = incremental ? prev.committed : []
  const committedOffset = incremental ? prev.committedOffset : 0
  const suffix = text.slice(committedOffset)
  const spans = parseTopLevelSpans(suffix)
  if (spans.length === 0) {
    return { text, committed, committedOffset, blocks: [...committed, suffix] }
  }
  // 保留末尾两个顶层块在后缀中，防止流式到达未闭合序号（如 "1. a\n\n2"）时拆断松散列表
  const commitCount = Math.max(0, spans.length - 2)
  if (commitCount === 0) {
    return {
      text,
      committed,
      committedOffset,
      blocks: [...committed, ...spans.map((span) => span.slice)],
    }
  }
  const nextCommitted = [...committed, ...spans.slice(0, commitCount).map((span) => span.slice)]
  const tail = spans.slice(commitCount)
  const tailStart = tail[0]?.start ?? 0
  const nextOffset = committedOffset + lineOffset(suffix, tailStart)
  return {
    text,
    committed: nextCommitted,
    committedOffset: nextOffset,
    blocks: [...nextCommitted, ...tail.map((span) => span.slice)],
  }
}
