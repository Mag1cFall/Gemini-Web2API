// ServiceConfig 对应 GET /api/config 返回与 PUT /api/config 接受的字段
export interface ServiceConfig {
  proxy_api_key: string
  proxy: string
  save_history: boolean
  continue_session: boolean
  nonstream_keepalive: boolean
  fake_stream: boolean
  task_thinking: boolean
  model_mapping: string
  hidden_models: string
  account_cooldown: string
  session_ttl: string
  init_timeout: string
  per_account_concurrency: number
  routing_strategy: 'round-robin' | 'fill-first' | 'least-used'
  log_level: 'debug' | 'info' | 'warn' | 'error'
  request_body_log: boolean
  log_file: boolean
  log_max_total_mb: number
  admin_auth_enabled: boolean
  admin_username: string
  admin_password_set: boolean
  listen_addr: string
  auth_states: string
  log_format: 'json' | 'text'
  // api_key_accounts 是 API key 可用账号的 .env 写法：key:账号|账号，逗号分隔
  api_key_accounts: string
  // account_order 是 fill-first 依次使用的账号 ID，逗号分隔
  account_order: string
  // model_accounts 是模型可用账号的 .env 写法：模型 ID:账号|账号，逗号分隔
  model_accounts: string
  // first_event_hedge 是首事件备用请求方式：off、auto 或等待秒数
  first_event_hedge: string
  first_event_hedge_models: string
  // first_event_timeout 是单次尝试等待首个上游事件的最长时间：off 或正整数秒
  first_event_timeout?: string
  // max_account_switches 是非额度失败时最多换号次数，空串表示每个可用账号各试一次
  max_account_switches?: string
  // max_quota_switches 是额度用尽时最多换号次数：off、0 或正整数
  max_quota_switches?: string
  // account_switch_interval 是换号前从上次失败起等待的最短秒数：off 或正整数秒
  account_switch_interval?: string
  local_mcp_enabled: boolean
  local_mcp_dir: string
  local_mcp_mode: 'readonly' | 'confirm' | 'auto'
  local_mcp_allow_command: boolean
  local_mcp_public_url: string
  local_mcp_listen_addr: string
  active_listen_addr: string
  restart_required: boolean
  restart_fields: string[]
  // invalid 是启动时取值无效、按默认值运行的 .env 项
  invalid: InvalidValue[]
  // locked 是由进程环境变量（env）或启动参数（flag）决定的配置项，键为 .env 名
  locked: Record<string, 'env' | 'flag'>
}

// InvalidValue 对应 internal/config 的 InvalidValue
export interface InvalidValue {
  key: string
  value: string
  reason: string
}

// editableKeys 是可写回 .env 的配置项
export const editableKeys = [
  'proxy_api_key',
  'proxy',
  'save_history',
  'continue_session',
  'nonstream_keepalive',
  'fake_stream',
  'task_thinking',
  'model_mapping',
  'hidden_models',
  'account_cooldown',
  'session_ttl',
  'init_timeout',
  'per_account_concurrency',
  'routing_strategy',
  'log_level',
  'request_body_log',
  'log_file',
  'log_max_total_mb',
  'admin_auth_enabled',
  'admin_username',
  'listen_addr',
  'auth_states',
  'log_format',
  'api_key_accounts',
  'account_order',
  'model_accounts',
  'first_event_hedge',
  'first_event_hedge_models',
  'first_event_timeout',
  'max_account_switches',
  'max_quota_switches',
  'account_switch_interval',
  'local_mcp_enabled',
  'local_mcp_dir',
  'local_mcp_mode',
  'local_mcp_allow_command',
  'local_mcp_public_url',
  'local_mcp_listen_addr',
] as const

// ConfigPatch 是提交给 PUT /api/config 的可写字段
export type ConfigPatch = Partial<
  Pick<ServiceConfig, (typeof editableKeys)[number]> & { admin_password: string }
>

// ProxyStatus 对应 GET /api/proxies 的 proxy，checked_at 在首次检测前省略
export interface ProxyStatus {
  id: string
  url: string
  healthy: boolean
  checked_at?: string
  latency_ms: number
  exit_ip?: string
  error?: string
  accounts: string[]
}

// LocalMCPArguments 是待批准写操作的完整参数
export interface LocalMCPArguments {
  path?: string
  content?: string
  old_text?: string
  new_text?: string
  command?: string
  timeout_seconds?: number
}

// LocalMCPStatus 对应 GET /api/local-mcp 的响应
export interface LocalMCPStatus {
  enabled: boolean
  dir: string
  mode: 'readonly' | 'confirm' | 'auto'
  allow_command: boolean
  public_url?: string
  tunnel_mode?: 'ssh' | 'custom' | ''
  tunnel_url?: string
  tunnel_error?: string
  tunnel_expires_at?: string
  // local_target 是自定义公网地址应反向代理到的本机地址
  local_target?: string
  app_name: string
  models: string[]
  tools: { name: string; title?: string; description: string; read_only: boolean }[]
  accounts: {
    account_id: string
    eligible: boolean
    registered: boolean
    // permissions_ok 为 false 且 registered 为 true 表示已登记但工具权限没有写入
    permissions_ok: boolean
    reason?: string
    updated_at?: string
  }[]
  pending: {
    id: string
    tool: string
    summary: string
    arguments?: LocalMCPArguments
    created_at: string
  }[]
  calls: {
    id: string
    tool: string
    summary: string
    status: string
    error?: string
    started_at: string
    duration_ms: number
  }[]
}
