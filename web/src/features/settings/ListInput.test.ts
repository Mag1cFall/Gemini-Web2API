import { describe, expect, it } from 'vitest'

import { mergePastedLines } from '@/features/settings/ListInput'

describe('mergePastedLines', () => {
  it('returns null for single line with trailing newline so native paste replaces selection', () => {
    expect(mergePastedLines(['http://old:1'], 0, 'http://new:2\n')).toBeNull()
    expect(mergePastedLines(['http://old:1'], 0, 'http://new:2\r\n')).toBeNull()
    expect(mergePastedLines(['http://old:1'], 0, 'http://new:2\r')).toBeNull()
  })

  it('splits CRLF, LF and standalone CR multi-line paste and deduplicates', () => {
    expect(mergePastedLines([''], 0, 'http://a:1\rhttp://b:2\r\nhttp://a:1\n')).toEqual([
      'http://a:1',
      'http://b:2',
    ])
    expect(mergePastedLines(['http://a:1'], 0, 'http://a:1\nhttp://b:2')).toEqual([
      'http://a:1',
      'http://b:2',
    ])
  })
})
