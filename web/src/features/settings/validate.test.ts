import { describe, expect, it } from 'vitest'

import type { ServiceConfig } from '@/features/settings/types'
import { validateSettings } from '@/features/settings/validate'

function baseConfig(patch: Partial<ServiceConfig> = {}): ServiceConfig {
  return {
    proxy_api_key: '',
    proxy: '',
    save_history: false,
    continue_session: false,
    nonstream_keepalive: false,
    fake_stream: false,
    task_thinking: false,
    model_mapping: '',
    hidden_models: '',
    account_cooldown: '2m',
    session_ttl: '30m',
    init_timeout: '20s',
    per_account_concurrency: 1,
    routing_strategy: 'round-robin',
    log_level: 'info',
    request_body_log: false,
    log_file: false,
    log_max_total_mb: 20,
    admin_auth_enabled: false,
    admin_username: 'admin',
    admin_password_set: false,
    listen_addr: '127.0.0.1:8007',
    auth_states: 'auth',
    log_format: 'text',
    api_key_accounts: '',
    account_order: '',
    model_accounts: '',
    first_event_hedge: 'off',
    first_event_hedge_models: '',
    first_event_timeout: 'off',
    max_account_switches: '',
    max_quota_switches: 'off',
    account_switch_interval: 'off',
    local_mcp_enabled: false,
    local_mcp_dir: '',
    local_mcp_mode: 'confirm',
    local_mcp_allow_command: false,
    local_mcp_public_url: '',
    local_mcp_listen_addr: '',
    active_listen_addr: '127.0.0.1:8007',
    restart_required: false,
    restart_fields: [],
    invalid: [],
    locked: {},
    ...patch,
  }
}

describe('validateSettings numeric switch & timeout fields', () => {
  it('rejects empty, NaN and 0 for first_event_timeout, account_switch_interval and first_event_hedge', () => {
    for (const bad of ['', 'NaN', '0']) {
      expect(
        validateSettings(baseConfig({ first_event_timeout: bad }), '', false).first_event_timeout,
      ).toBeTruthy()
      expect(
        validateSettings(baseConfig({ account_switch_interval: bad }), '', false)
          .account_switch_interval,
      ).toBeTruthy()
      expect(
        validateSettings(baseConfig({ first_event_hedge: bad }), '', false).first_event_hedge,
      ).toBeTruthy()
    }
  })

  it('rejects empty and NaN for max_quota_switches while allowing off and 0', () => {
    for (const bad of ['', 'NaN', '-1']) {
      expect(
        validateSettings(baseConfig({ max_quota_switches: bad }), '', false).max_quota_switches,
      ).toBeTruthy()
    }
    expect(
      validateSettings(baseConfig({ max_quota_switches: '0' }), '', false).max_quota_switches,
    ).toBeUndefined()
    expect(
      validateSettings(baseConfig({ max_quota_switches: 'off' }), '', false).max_quota_switches,
    ).toBeUndefined()
  })
})
