import { describe, expect, it } from 'vitest'

import {
  expandApiKeyMasks,
  groupApiKeysByMask,
  selectedApiKeyMasks,
} from '@/features/usage/apiKeyFilter'

describe('apiKeyFilter', () => {
  it('按可见掩码合并末 4 位相同的 key，选中一项覆盖该掩码的全部标识', () => {
    const labels = {
      hash_dev_1234: '••••1234',
      hash_prod_1234: '••••1234',
      hash_other_9999: '••••9999',
    }
    const groups = groupApiKeysByMask(
      ['hash_dev_1234', 'hash_prod_1234', 'hash_other_9999'],
      [],
      labels,
    )
    expect(groups.masks).toEqual(['••••1234', '••••9999'])
    expect(expandApiKeyMasks(['••••1234'], groups)).toEqual(['hash_dev_1234', 'hash_prod_1234'])
    expect(selectedApiKeyMasks(['hash_dev_1234', 'hash_prod_1234'], labels)).toEqual(['••••1234'])
  })

  it('保留地址栏中不在当前候选列表内的已选 key 标识', () => {
    const labels = { hash_old_1234: '••••1234', hash_new_1234: '••••1234' }
    const groups = groupApiKeysByMask(['hash_new_1234'], ['hash_old_1234'], labels)
    expect(groups.masks).toEqual(['••••1234'])
    expect(expandApiKeyMasks(['••••1234'], groups)).toEqual(['hash_new_1234', 'hash_old_1234'])
    expect(selectedApiKeyMasks(['hash_old_1234'], labels)).toEqual(['••••1234'])
  })
})
