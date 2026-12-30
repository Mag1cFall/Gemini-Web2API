import { defineMessages } from '@/lib/i18n'

const en = {
  title: 'Browser sign-in',
  hint: 'Open a fresh Chrome or Chromium window on the server. Your session stays in that browser. Only sign in on a host you trust and administer.',
  window: 'Use the separate window on the server desktop.',
  remote: 'After starting, select Show window to access the remote browser. Clipboard sync is off.',
  steps:
    'Sign in directly on Google and complete any two-step verification. Once Gemini opens, close the browser window and select Verify and add.',
  remoteSteps:
    'Show the window and sign in on Google. Keep the Gemini chat tab open and select Verify and add. The window closes after successful verification.',
  personal: 'Personal Gemini',
  start: 'Start sign-in',
  unavailable:
    'Browser sign-in is unavailable. Check that the server has Chrome or Chromium and a display, then retry.',
  show: 'Show window',
  hide: 'Hide window',
  connecting: 'Connecting to the browser…',
  disconnected: 'Window disconnected. Hide and reopen it to reconnect.',
  waiting: 'Waiting for sign-in',
  closed: 'Window closed. Ready to verify.',
  checking: 'Verifying sign-in…',
  remaining: '{seconds}s remaining',
  expired: 'Sign-in expired. Start again.',
  finish: 'Verify and add',
  added: 'Added {email}',
  failed: 'Could not verify sign-in.',
  reloginTitle: 'Browser re-sign-in',
  reloginHint:
    'Sign in again with the same Google account ({email}). Verifying preserves this account ID, proxy, and settings without creating a duplicate.',
  reloginAccount: 'Bound account',
  reloginSameEmailNotice:
    'Sign in with {email} and open the matching Gemini workspace. Signing in with another email is rejected and leaves the existing account unchanged.',
  reloginSteps:
    'Sign in directly on Google with {email} and complete any two-step verification. Once Gemini opens, close the browser window and select Verify and update.',
  reloginRemoteSteps:
    'Show the window and sign in on Google with {email}. Keep the Gemini chat tab open and select Verify and update. The window closes after successful verification.',
  reloginStart: 'Start re-sign-in',
  reloginFinish: 'Verify and update',
  reloginUpdated: 'Updated sign-in for {email}',
  refreshStatus: 'Refresh status',
  otherAccountBusy:
    'A browser re-sign-in window is already open for {email}. Only one window can run at a time; open that account to continue or cancel it first.',
  otherNewBusy:
    'A browser sign-in window for adding a new account is already open. Only one window can run at a time; open the import page to continue or cancel it first.',
  openOtherAccount: 'Open that account',
  openAddNew: 'Open import page',
  cancelOther: 'Cancel that window',
  otherCancelled: 'Cancelled the active sign-in window',
  closePanel: 'Hide',
}

export const browserLoginMessages = defineMessages({
  'zh-CN': {
    title: '浏览器登录',
    hint: '在服务端打开全新的独立 Chrome 或 Chromium 窗口。登录会话仅保留在该浏览器中。请只在自己信任并管理的主机上登录。',
    window: '请在服务端桌面的独立窗口中操作。',
    remote: '开始登录后，点击“显示窗口”操作远程浏览器。剪贴板同步已关闭。',
    steps:
      '请亲自在 Google 原站登录并按提示完成两步验证。进入 Gemini 后，关闭独立浏览器窗口，再点击“验证并添加”。',
    remoteSteps:
      '点击“显示窗口”完成 Google 登录。保持 Gemini 对话页打开，点击“验证并添加”。验证成功后窗口会自动关闭。',
    personal: '个人 Gemini',
    start: '开始登录',
    unavailable:
      '浏览器登录不可用。请检查服务端是否安装了 Chrome 或 Chromium，并确认显示环境可用后重试。',
    show: '显示窗口',
    hide: '隐藏窗口',
    connecting: '正在连接浏览器…',
    disconnected: '窗口连接已断开。可隐藏后重新显示以连接。',
    waiting: '等待登录',
    closed: '窗口已关闭，可以验证',
    checking: '正在验证登录…',
    remaining: '剩余 {seconds} 秒',
    expired: '登录已超时，请重新开始。',
    finish: '验证并添加',
    added: '已添加 {email}',
    failed: '验证未通过。',
    reloginTitle: '浏览器重新登录',
    reloginHint:
      '请使用原 Google 账号 {email} 重新登录。验证通过后会保留原账号 ID、代理与配置，不会新建重复账号。',
    reloginAccount: '当前账号',
    reloginSameEmailNotice:
      '必须使用原邮箱 {email} 完成登录并打开对应的 Gemini 页面；若登录了其他邮箱，验证会被拒绝且原账号保持不变。',
    reloginSteps:
      '请亲自在 Google 原站使用 {email} 登录并按提示完成两步验证。进入 Gemini 后，关闭独立浏览器窗口，再点击“验证并更新”。',
    reloginRemoteSteps:
      '点击“显示窗口”并使用 {email} 完成 Google 登录。保持 Gemini 对话页打开，点击“验证并更新”。验证成功后窗口会自动关闭。',
    reloginStart: '开始重新登录',
    reloginFinish: '验证并更新',
    reloginUpdated: '已更新 {email} 的登录',
    refreshStatus: '刷新状态',
    otherAccountBusy:
      '当前已有另一个账号（{email}）的重新登录窗口正在进行中。同一时间仅支持一个登录窗口，请前往继续或先取消该窗口。',
    otherNewBusy:
      '当前已有一个“添加新账号”的浏览器登录窗口正在进行中。同一时间仅支持一个登录窗口，请前往导入页继续或先取消该窗口。',
    openOtherAccount: '前往该账号',
    openAddNew: '前往导入页',
    cancelOther: '取消该窗口',
    otherCancelled: '已取消原有登录窗口',
    closePanel: '收起',
  },
  en,
  'zh-TW': en,
  ja: en,
  ko: en,
  fr: en,
  de: en,
})
