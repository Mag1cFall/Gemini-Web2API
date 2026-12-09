import { describe, expect, test } from 'vitest'

import {
  formatAccountBindings,
  maskKey,
  modelsForKey,
  parseAccountBindings,
  splitApiKeys,
} from './apiKeys'

describe('maskKey', () => {
  test('长 key 显示圆点加末 4 位，不足 8 字符的短 key 只显示后一半', () => {
    expect(maskKey('a')).toBe('••••')
    expect(maskKey('ab')).toBe('••••b')
    expect(maskKey('123')).toBe('••••3')
    expect(maskKey('dev')).toBe('••••v')
    expect(maskKey('1234')).toBe('••••34')
    expect(maskKey('123456')).toBe('••••456')
    expect(maskKey('sk-abcdefgh12345678')).toBe('••••5678')
  })
})

describe('splitApiKeys', () => {
  test('拆分逗号分隔的 key 并去掉空白与空项', () => {
    expect(splitApiKeys(' sk-a , , sk-b ')).toEqual(['sk-a', 'sk-b'])
    expect(splitApiKeys('')).toEqual([])
  })
})

describe('parseAccountBindings', () => {
  test('按最后一个冒号分开 key 与账号，账号以竖线分隔', () => {
    expect(parseAccountBindings('a:b:acc-1|acc-2,c:acc-3')).toEqual(
      new Map([
        ['a:b', ['acc-1', 'acc-2']],
        ['c', ['acc-3']],
      ]),
    )
  })

  test('空串没有绑定', () => {
    expect(parseAccountBindings('').size).toBe(0)
  })
})

describe('formatAccountBindings', () => {
  test('按名称排序写成 名称:账号|账号，没有账号的名称不写', () => {
    expect(
      formatAccountBindings(
        new Map([
          ['gemini-4-carbon', ['acc-2', 'acc-1']],
          ['gemini-4-hydrogen', ['acc-3']],
          ['gemini-4-argon', []],
        ]),
      ),
    ).toBe('gemini-4-carbon:acc-2|acc-1,gemini-4-hydrogen:acc-3')
  })
})

describe('modelsForKey', () => {
  const models = [
    { id: 'only-a', accounts: ['acc-a'] },
    { id: 'both', accounts: ['acc-a', 'acc-b'] },
  ]

  test('绑定了账号的 key 只保留这些账号提供的模型', () => {
    expect(modelsForKey(models, ['acc-b']).map((model) => model.id)).toEqual(['both'])
  })

  test('未绑定的 key 保留全部模型', () => {
    expect(modelsForKey(models, undefined)).toEqual(models)
  })
})
