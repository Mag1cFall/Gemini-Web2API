import { Badge } from '@/components/ui/badge'
import { importMessages } from '@/features/accounts/messages'
import { fill, useMessages } from '@/lib/i18n'

// cookieChecks 是导入与就地更新共用的 Cookie 检查项：required 为后端解析硬性必需项，其余为诊断项
const cookieChecks = [
  { name: 'SAPISID', required: true },
  { name: '__Secure-1PSID', required: true },
  { name: '__Secure-1PSIDTS', required: false },
  { name: 'OSID', required: false },
  { name: '__Secure-OSID', required: false },
] as const

// hasCookie 报告粘贴的文本中是否出现名为 name 的 Cookie
function hasCookie(text: string, name: string) {
  return new RegExp('(^|[^A-Za-z0-9_-])' + name + '([^A-Za-z0-9_-]|$)').test(text)
}

// CookieStatusChips 渲染粘贴 Cookie 中必需项与诊断项的实时识别徽标，导入页与就地更新对话框共用
export function CookieStatusChips({ cookies }: { cookies: string }) {
  const m = useMessages(importMessages)
  return (
    <>
      {cookieChecks.map(({ name, required }) =>
        hasCookie(cookies, name) ? (
          <Badge key={name} tone="success">
            {name}
          </Badge>
        ) : (
          <Badge key={name} tone={required ? 'error' : 'warning'}>
            {fill(m.cookieMissing, { name })}
          </Badge>
        ),
      )}
    </>
  )
}
