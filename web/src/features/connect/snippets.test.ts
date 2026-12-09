import { describe, expect, test } from 'vitest'

import {
  agentPrompt,
  ccSwitchClaude,
  claudeEnv,
  claudeSettings,
  codexEnv,
  curlAnthropic,
  curlGemini,
  curlOpenai,
  dshEnv,
  dshPatch,
  dshProtocols,
  homeFile,
  magpieImport,
  magpieLink,
  ompEnv,
  ompModels,
  piConfig,
} from './snippets'

const input = {
  origin: 'http://127.0.0.1:8007',
  key: `a b$c&d"e'f`,
  model: `mo"del'x`,
  smallModel: 'small',
  models: [],
}

describe('环境变量命令', () => {
  test('POSIX shell 用单引号字面量，单引号写成结束引号、转义单引号与重新开始', () => {
    expect(codexEnv(input, 'unix')).toBe(`export GEMINI_WEB2API_KEY='a b$c&d"e'\\''f'\ncodex`)
    expect(claudeEnv(input, 'unix').split('\n')[0]).toBe(
      `export ANTHROPIC_BASE_URL='http://127.0.0.1:8007'`,
    )
  })

  test('PowerShell 用单引号字面量，单引号写两遍', () => {
    expect(codexEnv(input, 'windows')).toBe(`$env:GEMINI_WEB2API_KEY = 'a b$c&d"e''f'\ncodex`)
  })

  test('PowerShell 把弯单引号当作单引号，同样写两遍', () => {
    expect(codexEnv({ ...input, key: 'x\u2019y\u2018z' }, 'windows')).toBe(
      `$env:GEMINI_WEB2API_KEY = 'x\u2019\u2019y\u2018\u2018z'\ncodex`,
    )
  })
})

describe('curl 命令', () => {
  const key = `a b$c&d"e'\\''f`

  test('OpenAI 的地址、key 与请求体都是 POSIX 字面量，模型按 JSON 转义', () => {
    expect(curlOpenai(input).split('\n')).toEqual([
      `curl 'http://127.0.0.1:8007/v1/chat/completions' \\`,
      `  -H 'Authorization: Bearer ${key}' \\`,
      '  -H "Content-Type: application/json" \\',
      `  -d '{"model": "mo\\"del'\\''x", "stream": true, "messages": [{"role": "user", "content": "Hello"}]}'`,
    ])
  })

  test('Anthropic 的 key 与模型都是 POSIX 字面量', () => {
    const lines = curlAnthropic(input).split('\n')
    expect(lines[1]).toBe(`  -H 'x-api-key: ${key}' \\`)
    expect(lines[4]).toContain(`'{"model": "mo\\"del'\\''x", "max_tokens": 1024,`)
  })

  test('Gemini 的地址与 key 都是 POSIX 字面量', () => {
    const lines = curlGemini(input).split('\n')
    expect(lines[0]).toBe(
      `curl 'http://127.0.0.1:8007/v1beta/models/mo"del'\\''x:generateContent' \\`,
    )
    expect(lines[1]).toBe(`  -H 'x-goog-api-key: ${key}' \\`)
  })
})

describe('agent 接入配置', () => {
  const agent = {
    origin: 'http://127.0.0.1:8007',
    key: 'k',
    model: 'gemini-4-carbon',
    smallModel: 'small',
    models: [{ id: 'gemini-4-carbon', name: '4 Carbon' }],
  }

  test('omp 经所选协议接入，模型写入配置，key 取自环境变量', () => {
    expect(ompModels(agent, 'gemini')).toContain('baseUrl: http://127.0.0.1:8007/v1beta')
    expect(ompModels(agent, 'gemini')).toContain('api: google-generative-ai')
    expect(ompModels(agent, 'anthropic')).toContain('baseUrl: http://127.0.0.1:8007\n')
    expect(ompModels(agent, 'anthropic')).toContain('api: anthropic-messages')
    expect(ompModels(agent, 'gemini')).toContain('- id: gemini-4-carbon')
    expect(ompEnv(agent, 'unix')).toBe(
      "export GEMINI_WEB2API_KEY='k'\nomp --provider gemini-web2api --model gemini-4-carbon",
    )
  })

  test('Claude Code 环境变量与设置包含 Fable/Opus/Sonnet/Haiku 四档与 CC Switch 链接', () => {
    const tiered = {
      ...agent,
      tiers: {
        fable: 'gemini-4-neon',
        opus: 'gemini-4-carbon',
        sonnet: 'gemini-4-hydrogen',
        haiku: 'gemini-3.5-flash-lite',
      },
    }
    const env = claudeEnv(tiered, 'unix')
    expect(env).toContain("ANTHROPIC_DEFAULT_FABLE_MODEL='gemini-4-neon'")
    expect(env).toContain("ANTHROPIC_DEFAULT_OPUS_MODEL='gemini-4-carbon'")
    expect(env).toContain("ANTHROPIC_DEFAULT_SONNET_MODEL='gemini-4-hydrogen'")
    expect(env).toContain("ANTHROPIC_DEFAULT_HAIKU_MODEL='gemini-3.5-flash-lite'")
    const settings = JSON.parse(claudeSettings(tiered)) as { env: Record<string, string> }
    expect(settings.env.ANTHROPIC_DEFAULT_FABLE_MODEL).toBe('gemini-4-neon')
    expect(settings.env.ANTHROPIC_DEFAULT_SONNET_MODEL).toBe('gemini-4-hydrogen')
    const cc = new URL(ccSwitchClaude(tiered))
    expect(cc.protocol).toBe('ccswitch:')
    expect(cc.searchParams.get('app')).toBe('claude')
    expect(cc.searchParams.get('endpoint')).toBe('http://127.0.0.1:8007')
    expect(cc.searchParams.get('opusModel')).toBe('gemini-4-carbon')
    expect(cc.searchParams.get('sonnetModel')).toBe('gemini-4-hydrogen')
    expect(cc.searchParams.get('haikuModel')).toBe('gemini-3.5-flash-lite')
  })

  test('Magpie 导入命令用双引号包裹并带四种协议的地址与 key', () => {
    const cmd = magpieImport(agent)
    expect(cmd.startsWith('magpie import -y "magpie://import?')).toBe(true)
    expect(cmd.endsWith('"')).toBe(true)
    const link = new URL(magpieLink(agent))
    expect(link.protocol).toBe('magpie:')
    expect(link.searchParams.get('chat')).toBe('http://127.0.0.1:8007/v1')
    expect(link.searchParams.get('anthropic')).toBe('http://127.0.0.1:8007')
    expect(link.searchParams.get('gemini')).toBe('http://127.0.0.1:8007/v1beta')
    expect(link.searchParams.get('key')).toBe('k')
  })

  test('pi 的 apiKey 带 $ 环境变量前缀，dsh 支持四种协议并用 dsh web 启动', () => {
    const pi = JSON.parse(piConfig(agent, 'gemini')) as {
      providers: Record<string, { apiKey: string; api: string }>
    }
    expect(pi.providers['gemini-web2api']?.apiKey).toBe('$GEMINI_WEB2API_KEY')
    expect(pi.providers['gemini-web2api']?.api).toBe('google-generative-ai')
    expect(dshProtocols).toEqual(['chat', 'responses', 'anthropic', 'gemini'])
    expect(dshPatch(agent, 'gemini')).toContain('api: google-generative-ai')
    expect(dshEnv(agent, 'unix')).toBe("export GEMINI_WEB2API_KEY='k'\ndsh web")
    expect(dshEnv(agent, 'windows')).toBe("$env:GEMINI_WEB2API_KEY = 'k'\ndsh web")
  })

  test('homeFile 按终端输出 Unix 或 Windows 用户目录路径', () => {
    expect(homeFile('unix', '.codex/config.toml')).toBe('~/.codex/config.toml')
    expect(homeFile('windows', '.codex/config.toml')).toBe('%USERPROFILE%\\.codex\\config.toml')
    expect(homeFile('windows', '.dsh/cordis.patch.yml')).toBe(
      '%USERPROFILE%\\.dsh\\cordis.patch.yml',
    )
  })
})

describe('AI 代理接入指令', () => {
  test('包含三种协议的地址、key、模型与连通检查请求', () => {
    const prompt = agentPrompt({ ...input, key: 'sk-test', model: 'gemini-pro' })
    expect(prompt).toContain('http://127.0.0.1:8007/v1' + '\n')
    expect(prompt).toContain('Anthropic-compatible base URL: http://127.0.0.1:8007' + '\n')
    expect(prompt).toContain('Gemini-compatible base URL: http://127.0.0.1:8007' + '\n')
    expect(prompt).toContain('http://127.0.0.1:8007/mcp')
    expect(prompt).toContain('API key: sk-test')
    expect(prompt).toContain('Model: gemini-pro')
    expect(prompt).toContain("curl 'http://127.0.0.1:8007/v1/chat/completions'")
  })
})
