import { describe, expect, test } from 'vitest'

import { cardReason, upstreamTextStats } from './format'
import { logsMessages } from './messages'

describe('日志卡片速度与原因格式化', () => {
  const m = logsMessages['zh-CN']

  test('上游正文只计首末正文间的增量，不把思考、首块或收尾算入速率', () => {
    const request = {
      state: 'completed' as const,
      first_event_ms: 500,
      duration_ms: 13_000,
      usage: { output_tokens: 100, after_first_tokens: 99 },
      upstream_text: {
        first_ms: 2000,
        last_ms: 3000,
        span_us: 1_000_000,
        after_first_estimated_tokens: 1,
        after_first_bytes: 3,
      },
    }
    expect(upstreamTextStats(request)).toEqual({
      firstMs: 2000,
      tailMs: 10_000,
      tokensPerSecond: 1,
      bytesPerSecond: 3,
    })
    expect(upstreamTextStats({ ...request, state: 'cancelled' })).toBeUndefined()
    expect(upstreamTextStats({ ...request, state: 'failed' })).toBeUndefined()
    expect(upstreamTextStats({ state: 'completed', duration_ms: 13_000 })).toBeUndefined()
    expect(upstreamTextStats({ ...request, duration_ms: 2500 })).toBeUndefined()
    const single = upstreamTextStats({
      ...request,
      upstream_text: { ...request.upstream_text, last_ms: 2000 },
    })
    expect(single?.firstMs).toBe(2000)
    expect(single?.tokensPerSecond).toBeUndefined()
    expect(single?.bytesPerSecond).toBeUndefined()
    const merged = upstreamTextStats({
      ...request,
      upstream_text: { ...request.upstream_text, after_first_estimated_tokens: 0 },
    })
    expect(merged?.tokensPerSecond).toBeUndefined()
    expect(merged?.bytesPerSecond).toBe(3)
  })

  test('模型不可用错误在卡片正面只显示模型名，不列出全部可用模型', () => {
    const raw =
      'model "no-such-model" is unavailable; available models: gemini-4-carbon, gemini-4-hydrogen, gemini-4-neon'
    expect(cardReason(raw, m)).toBe('模型 no-such-model 不可用')
    expect(cardReason(raw, logsMessages.en)).toBe('Model no-such-model is unavailable')
  })

  test('上游状态码转为新用户能懂的中文与英文说明，不显示裸错误码', () => {
    expect(cardReason('Gemini Web 返回错误码 1155', m)).toBe('官网当前繁忙，请稍后重试')
    expect(cardReason('Gemini Web 返回错误码 1155', logsMessages.en)).toBe(
      'Gemini Web is temporarily busy; try again shortly',
    )
    expect(cardReason('Gemini Web 账号的当前模型用量已达上限 (1037)', m)).toBe(
      'Gemini Web 账号的当前模型用量已达上限',
    )
    expect(cardReason('Gemini Web 返回错误码 1033', m)).toBe(m.codeAuthRequired)
    expect(cardReason('Gemini Web 返回错误码 1061', m)).toBe(m.codeModelUnavailable)
  })
})
