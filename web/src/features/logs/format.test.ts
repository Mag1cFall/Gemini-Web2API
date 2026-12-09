import { describe, expect, test } from 'vitest'

import { averageSpeed, cardReason } from './format'
import { logsMessages } from './messages'

describe('日志卡片速度与原因格式化', () => {
  const m = logsMessages['zh-CN']

  test('平均速度按首块之后的 token 与时间计算，整段输出在首块到齐时不显示速度', () => {
    expect(
      averageSpeed(
        {
          input_tokens: 10,
          reasoning_tokens: 0,
          reply_tokens: 100,
          output_tokens: 100,
          after_first_tokens: 99,
          total_tokens: 110,
        },
        500,
        1500,
      ),
    ).toBeCloseTo(99.0, 5)

    expect(
      averageSpeed(
        {
          input_tokens: 10,
          reasoning_tokens: 0,
          reply_tokens: 100,
          output_tokens: 100,
          after_first_tokens: 1,
          total_tokens: 110,
        },
        500,
        1500,
      ),
    ).toBeCloseTo(1.0, 5)

    expect(
      averageSpeed(
        {
          input_tokens: 10,
          reasoning_tokens: 0,
          reply_tokens: 100,
          output_tokens: 100,
          after_first_tokens: 0,
          total_tokens: 110,
        },
        500,
        501,
      ),
    ).toBeUndefined()

    expect(
      averageSpeed(
        {
          input_tokens: 10,
          reasoning_tokens: 0,
          reply_tokens: 100,
          output_tokens: 100,
          total_tokens: 110,
        },
        500,
        501,
      ),
    ).toBeUndefined()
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
