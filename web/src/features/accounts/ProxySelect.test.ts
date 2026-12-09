import { describe, expect, it } from 'vitest'

import { resolveProxySelectMode } from '@/features/accounts/proxySelectMode'

describe('resolveProxySelectMode', () => {
  it('switches to pool entry once proxies finish loading instead of staying stuck on custom', () => {
    // 首次打开对话框时代理池尚未返回（poolIDs=[]）
    expect(resolveProxySelectMode('pool:abc123', [], false)).toBe('__custom__')
    // 代理池返回后自动选中对应条目（未锁死 customOpen）
    expect(resolveProxySelectMode('pool:abc123', ['pool:abc123'], false)).toBe('pool:abc123')
  })

  it('keeps non-pool custom proxy on custom mode', () => {
    expect(resolveProxySelectMode('http://127.0.0.1:7890', ['pool:abc123'], false)).toBe(
      '__custom__',
    )
  })
})
