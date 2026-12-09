import { describe, expect, test } from 'vitest'

import { advanceMarkdownBlocks, emptyMarkdownStream, splitMarkdownBlocks } from './markdown'

describe('splitMarkdownBlocks', () => {
  test('按顶层空行切分段落，围栏代码块内部的空行不切分', () => {
    const md = [
      '# 标题',
      '',
      '第一段正文',
      '',
      '```ts',
      'const a = 1',
      '',
      'const b = 2',
      '```',
      '',
      '结尾段落',
    ].join('\n')
    expect(splitMarkdownBlocks(md)).toEqual([
      '# 标题',
      '第一段正文',
      '```ts\nconst a = 1\n\nconst b = 2\n```',
      '结尾段落',
    ])
  })

  test('流式未闭合的代码块保留为最后一块', () => {
    const md = '说明\n\n```python\ndef f():\n\n    return 1'
    expect(splitMarkdownBlocks(md)).toEqual(['说明', '```python\ndef f():\n\n    return 1'])
  })

  test('带空行的有序列表保持为同一顶层块', () => {
    const md = '1. Install\n\n2. Run'
    expect(splitMarkdownBlocks(md)).toEqual([md])
  })
})

describe('advanceMarkdownBlocks', () => {
  test('流式逐段追加时推进已完成偏移，已完成的块不再重解析，且不拆断松散列表', () => {
    const chunks = [
      '# 第一节\n\n',
      '第一段说明。\n\n',
      '1. Install\n\n2',
      '. Run\n\n',
      '```ts\nconst x = 1\n\nconst y = 2\n```\n\n',
      '收尾段落。',
    ]
    let acc = ''
    let state = emptyMarkdownStream
    for (const chunk of chunks) {
      acc += chunk
      state = advanceMarkdownBlocks(state, acc)
    }
    expect(state.committedOffset).toBeGreaterThan(0)
    expect(state.committed.length).toBeGreaterThanOrEqual(3)
    expect(state.blocks).toEqual([
      '# 第一节',
      '第一段说明。',
      '1. Install\n\n2. Run',
      '```ts\nconst x = 1\n\nconst y = 2\n```',
      '收尾段落。',
    ])
  })

  test('长文档逐块流式追加时，待解析后缀始终局限在末尾两块内', () => {
    let acc = ''
    let state = emptyMarkdownStream
    for (let i = 1; i <= 30; i++) {
      acc +=
        (i > 1 ? '\n\n' : '') + `第 ${String(i)} 段正文，包含 **加粗** 与 \`代码_${String(i)}\`。`
      state = advanceMarkdownBlocks(state, acc)
    }
    expect(state.blocks).toHaveLength(30)
    expect(state.committed).toHaveLength(28)
    expect(acc.length - state.committedOffset).toBeLessThan(120)
  })
})
