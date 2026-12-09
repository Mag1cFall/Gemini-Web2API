// ClaudeTiers 是 Claude Code 四个档位对应的模型 ID
export interface ClaudeTiers {
  fable: string
  opus: string
  sonnet: string
  haiku: string
}

// SnippetInput 是生成客户端配置所需的地址、key 与模型
export interface SnippetInput {
  origin: string
  key: string
  model: string
  smallModel: string
  tiers?: ClaudeTiers
  models: { id: string; name: string }[]
}

// Shell 是环境变量写法对应的终端
export type Shell = 'unix' | 'windows'

// ClientProtocol 是客户端连接本服务使用的接入协议
export type ClientProtocol = 'chat' | 'responses' | 'anthropic' | 'gemini'

// clientProtocolNames 是各接入协议的显示名称
export const clientProtocolNames: Record<ClientProtocol, string> = {
  chat: 'OpenAI Chat Completions',
  responses: 'OpenAI Responses',
  anthropic: 'Anthropic Messages',
  gemini: 'Gemini API',
}

// providerApis 是 pi、omp、dsh 与 OpenClaw 配置的 api 字段在各协议下的取值
const providerApis: Record<ClientProtocol, string> = {
  chat: 'openai-completions',
  responses: 'openai-responses',
  anthropic: 'anthropic-messages',
  gemini: 'google-generative-ai',
}

// openCodePackages 是 OpenCode 各协议使用的 AI SDK 包
const openCodePackages: Record<ClientProtocol, string> = {
  chat: '@ai-sdk/openai-compatible',
  responses: '@ai-sdk/openai',
  anthropic: '@ai-sdk/anthropic',
  gemini: '@ai-sdk/google',
}

// homeFile 按终端返回用户目录下的配置文件路径
export function homeFile(shell: Shell, relative: string) {
  return shell === 'windows' ? `%USERPROFILE%\\${relative.replaceAll('/', '\\')}` : `~/${relative}`
}

// protocolURL 是各协议的 API 地址：OpenAI 两种协议带 /v1，Gemini 带 /v1beta，Anthropic 为服务地址
export function protocolURL(origin: string, protocol: ClientProtocol) {
  return {
    chat: origin + '/v1',
    responses: origin + '/v1',
    anthropic: origin,
    gemini: origin + '/v1beta',
  }[protocol]
}

// cherryHost 是 Cherry Studio 各提供商类型的 API 地址：OpenAI 两种类型带 /v1，Gemini 与 Anthropic 为服务地址
export function cherryHost(origin: string, protocol: ClientProtocol) {
  return protocol === 'chat' || protocol === 'responses' ? origin + '/v1' : origin
}

// posixQuote 返回 POSIX shell 的单引号字面量
function posixQuote(value: string) {
  return "'" + value.replaceAll("'", "'\\''") + "'"
}

// powershellQuote 返回 PowerShell 的单引号字面量，PowerShell 把弯单引号也当作单引号
function powershellQuote(value: string) {
  return "'" + value.replace(/['‘’‚‛]/g, '$&$&') + "'"
}

// envBlock 按终端写出设置环境变量的命令，command 是随后执行的命令
function envBlock(shell: Shell, vars: [string, string][], command: string) {
  const lines =
    shell === 'windows'
      ? vars.map(([name, value]) => `$env:${name} = ${powershellQuote(value)}`)
      : vars.map(([name, value]) => `export ${name}=${posixQuote(value)}`)
  return [...lines, command].join('\n')
}

// claudeTiers 返回 Claude Code 四档模型，未单独指定时前三个档位跟随主模型、Haiku 跟随后台任务模型
function claudeTiers(input: SnippetInput): ClaudeTiers {
  return (
    input.tiers ?? {
      fable: input.model,
      opus: input.model,
      sonnet: input.model,
      haiku: input.smallModel,
    }
  )
}

// claudeVars 是 Claude Code 使用的环境变量，含 Fable、Opus、Sonnet、Haiku 四档模型
function claudeVars(input: SnippetInput): [string, string][] {
  const tiers = claudeTiers(input)
  return [
    ['ANTHROPIC_BASE_URL', input.origin],
    ['ANTHROPIC_AUTH_TOKEN', input.key],
    ['ANTHROPIC_MODEL', input.model],
    ['ANTHROPIC_DEFAULT_FABLE_MODEL', tiers.fable],
    ['ANTHROPIC_DEFAULT_OPUS_MODEL', tiers.opus],
    ['ANTHROPIC_DEFAULT_SONNET_MODEL', tiers.sonnet],
    ['ANTHROPIC_DEFAULT_HAIKU_MODEL', tiers.haiku],
  ]
}

// ccSwitchFormats 是 CC Switch 深度链接协议 v1 的 apiFormat 取值
const ccSwitchFormats: Record<ClientProtocol, string> = {
  chat: 'openai_chat',
  responses: 'openai_responses',
  anthropic: 'anthropic',
  gemini: 'gemini',
}

// ccSwitchLink 返回 CC Switch 导入提供商的深度链接
function ccSwitchLink(app: string, params: Record<string, string>) {
  const query = new URLSearchParams({
    resource: 'provider',
    app,
    name: 'Gemini-Web2API',
    ...params,
  })
  return `ccswitch://v1/import?${query.toString()}`
}

// ccSwitchClaude 返回 Claude Code 导入 CC Switch 的深度链接
export function ccSwitchClaude(input: SnippetInput) {
  const tiers = claudeTiers(input)
  return ccSwitchLink('claude', {
    endpoint: input.origin,
    apiKey: input.key,
    apiFormat: 'anthropic',
    model: input.model,
    opusModel: tiers.opus,
    sonnetModel: tiers.sonnet,
    haikuModel: tiers.haiku,
  })
}

// ccSwitchCodex 返回 Codex 导入 CC Switch 的深度链接
export function ccSwitchCodex(input: SnippetInput) {
  return ccSwitchLink('codex', {
    endpoint: input.origin + '/v1',
    apiKey: input.key,
    apiFormat: 'openai_responses',
    model: input.model,
  })
}

// ccSwitchOpenCode 返回 OpenCode 导入 CC Switch 的深度链接
export function ccSwitchOpenCode(input: SnippetInput, protocol: ClientProtocol) {
  return ccSwitchLink('opencode', {
    endpoint: protocol === 'anthropic' ? input.origin + '/v1' : protocolURL(input.origin, protocol),
    apiKey: input.key,
    apiFormat: ccSwitchFormats[protocol],
    model: input.model,
  })
}

// ccSwitchOpenClaw 返回 OpenClaw 导入 CC Switch 的深度链接
export function ccSwitchOpenClaw(input: SnippetInput, protocol: ClientProtocol) {
  return ccSwitchLink('openclaw', {
    endpoint: protocolURL(input.origin, protocol),
    apiKey: input.key,
    apiFormat: ccSwitchFormats[protocol],
    model: input.model,
  })
}

// claudeEnv 是启动 Claude Code 的终端命令
export function claudeEnv(input: SnippetInput, shell: Shell) {
  return envBlock(shell, claudeVars(input), 'claude')
}

// claudeSettings 是 ~/.claude/settings.json 的 env 段
export function claudeSettings(input: SnippetInput) {
  return JSON.stringify({ env: Object.fromEntries(claudeVars(input)) }, null, 2)
}

// codexConfig 是 ~/.codex/config.toml，以 Responses 协议接入
export function codexConfig(input: SnippetInput) {
  return [
    `model = "${input.model}"`,
    'model_provider = "gemini-web2api"',
    '',
    '[model_providers.gemini-web2api]',
    'name = "Gemini-Web2API"',
    `base_url = "${input.origin}/v1"`,
    'env_key = "GEMINI_WEB2API_KEY"',
    'wire_api = "responses"',
  ].join('\n')
}

// codexEnv 是设置 Codex 所读 key 的终端命令
export function codexEnv(input: SnippetInput, shell: Shell) {
  return envBlock(shell, [['GEMINI_WEB2API_KEY', input.key]], 'codex')
}

// opencodeConfig 是 ~/.config/opencode/opencode.json 中的自定义提供商，AI SDK 的 Anthropic 提供商在 baseURL 后直接拼 /messages；模型声明可收图片与 PDF 附件
export function opencodeConfig(input: SnippetInput, protocol: ClientProtocol) {
  return JSON.stringify(
    {
      $schema: 'https://opencode.ai/config.json',
      provider: {
        'gemini-web2api': {
          npm: openCodePackages[protocol],
          name: 'Gemini-Web2API',
          options: {
            baseURL:
              protocol === 'anthropic' ? input.origin + '/v1' : protocolURL(input.origin, protocol),
            apiKey: input.key,
          },
          models: Object.fromEntries(
            input.models.map((model) => [
              model.id,
              {
                name: model.name,
                attachment: true,
                modalities: { input: ['text', 'image', 'pdf'], output: ['text'] },
              },
            ]),
          ),
        },
      },
      model: 'gemini-web2api/' + input.model,
    },
    null,
    2,
  )
}

// openclawConfig 是 OpenClaw 的配置文件，默认模型为所选模型
export function openclawConfig(input: SnippetInput, protocol: ClientProtocol) {
  return JSON.stringify(
    {
      agents: { defaults: { model: { primary: 'gemini-web2api/' + input.model } } },
      models: {
        providers: {
          'gemini-web2api': {
            baseUrl: protocolURL(input.origin, protocol),
            apiKey: input.key,
            api: providerApis[protocol],
            models: input.models,
          },
        },
      },
    },
    null,
    2,
  )
}

// ompModels 是 omp 的模型配置文件，按所选协议接入
export function ompModels(input: SnippetInput, protocol: ClientProtocol) {
  return [
    'providers:',
    '  gemini-web2api:',
    `    baseUrl: ${protocolURL(input.origin, protocol)}`,
    `    api: ${providerApis[protocol]}`,
    '    apiKey: GEMINI_WEB2API_KEY',
    '    models:',
    ...input.models.map((model) => `      - id: ${model.id}`),
  ].join('\n')
}

// ompEnv 是设置 key 后启动 omp 的终端命令
export function ompEnv(input: SnippetInput, shell: Shell) {
  return envBlock(
    shell,
    [['GEMINI_WEB2API_KEY', input.key]],
    `omp --provider gemini-web2api --model ${input.model}`,
  )
}

// piConfig 是 pi 的 ~/.pi/agent/models.json，key 取自环境变量
export function piConfig(input: SnippetInput, protocol: ClientProtocol) {
  return JSON.stringify(
    {
      providers: {
        'gemini-web2api': {
          baseUrl: protocolURL(input.origin, protocol),
          api: providerApis[protocol],
          apiKey: '$GEMINI_WEB2API_KEY',
          models: input.models.map((model) => ({
            id: model.id,
            name: model.name,
            reasoning: true,
            input: ['text', 'image'],
          })),
        },
      },
    },
    null,
    2,
  )
}

// piEnv 是设置 key 后启动 pi 的终端命令
export function piEnv(input: SnippetInput, shell: Shell) {
  return envBlock(
    shell,
    [['GEMINI_WEB2API_KEY', input.key]],
    `pi --provider gemini-web2api --model ${input.model}`,
  )
}

// dshProtocols 是 dsh 支持的接入协议
export const dshProtocols: ClientProtocol[] = ['chat', 'responses', 'anthropic', 'gemini']

// dshPatch 是 dsh 的全局补丁文件，登记提供商并设为默认模型
export function dshPatch(input: SnippetInput, protocol: ClientProtocol) {
  return [
    '- id: llm-pi-ai',
    '  config:',
    '    providers:',
    '      gemini-web2api:',
    `        api: ${providerApis[protocol]}`,
    `        baseURL: ${protocolURL(input.origin, protocol)}`,
    '        apiKeyEnv: GEMINI_WEB2API_KEY',
    '        models:',
    ...input.models.map((model) => `          - id: ${model.id}`),
    '- id: agent-default-model',
    '  config:',
    '    provider: gemini-web2api',
    `    model: ${input.model}`,
  ].join('\n')
}

// dshEnv 是设置 key 后启动 dsh 的终端命令
export function dshEnv(input: SnippetInput, shell: Shell) {
  return envBlock(shell, [['GEMINI_WEB2API_KEY', input.key]], 'dsh web')
}

// agyConfig 是 ~/.gemini/antigravity-cli/settings.json，让 agy 使用 Gemini 接口
export function agyConfig() {
  return JSON.stringify({ modelProvider: 'gemini' }, null, 2)
}

// agyEnv 是设置 Gemini key 与基地址后启动 agy 的终端命令
export function agyEnv(input: SnippetInput, shell: Shell) {
  return envBlock(
    shell,
    [
      ['GEMINI_API_KEY', input.key],
      ['GOOGLE_GEMINI_BASE_URL', input.origin],
    ],
    'agy',
  )
}

// magpieLink 返回把本服务导入 Magpie 的深度链接，模型由 Magpie 从 /v1/models 读取
export function magpieLink(input: SnippetInput) {
  const query = new URLSearchParams({
    name: 'Gemini-Web2API',
    chat: input.origin + '/v1',
    responses: input.origin + '/v1',
    anthropic: input.origin,
    gemini: input.origin + '/v1beta',
    key: input.key,
  })
  return `magpie://import?${query.toString()}`
}

// magpieImport 是把本服务导入 Magpie 的命令，双引号在 bash、PowerShell 与 cmd 中均可执行
export function magpieImport(input: SnippetInput) {
  return `magpie import -y "${magpieLink(input)}"`
}

// agentPrompt 是交给 Claude Code、Codex 等 AI 代理执行的接入指令：服务地址、key、模型、要做的配置与连通检查
export function agentPrompt(input: SnippetInput) {
  return [
    'Configure the AI coding tools on this machine to use my local Gemini-Web2API service.',
    '',
    'Service:',
    `- OpenAI-compatible base URL (Chat Completions and Responses): ${input.origin}/v1`,
    `- Anthropic-compatible base URL: ${input.origin}`,
    `- Gemini-compatible base URL: ${input.origin}`,
    `- MCP (Streamable HTTP): ${input.origin}/mcp`,
    `- API key: ${input.key}`,
    `- Model: ${input.model}`,
    `- Model list: GET ${input.origin}/v1/models`,
    '',
    'Steps:',
    '1. Find which clients are installed (Claude Code, Codex, OpenCode and others) and point each one',
    '   at the service above with its matching protocol. Back up every config file before changing it.',
    '2. Check the connection with this request and confirm it returns a reply:',
    '',
    curlOpenai(input),
    '',
    '3. Tell me which clients you configured, which files you changed, and the result of the check.',
  ].join('\n')
}

// curlOpenai 是 OpenAI Chat Completions 的流式请求
export function curlOpenai(input: SnippetInput) {
  return [
    `curl ${posixQuote(input.origin + '/v1/chat/completions')} \\`,
    `  -H ${posixQuote('Authorization: Bearer ' + input.key)} \\`,
    '  -H "Content-Type: application/json" \\',
    `  -d ${posixQuote(`{"model": ${JSON.stringify(input.model)}, "stream": true, "messages": [{"role": "user", "content": "Hello"}]}`)}`,
  ].join('\n')
}

// curlAnthropic 是 Anthropic Messages 请求
export function curlAnthropic(input: SnippetInput) {
  return [
    `curl ${posixQuote(input.origin + '/v1/messages')} \\`,
    `  -H ${posixQuote('x-api-key: ' + input.key)} \\`,
    '  -H "anthropic-version: 2023-06-01" \\',
    '  -H "Content-Type: application/json" \\',
    `  -d ${posixQuote(`{"model": ${JSON.stringify(input.model)}, "max_tokens": 1024, "messages": [{"role": "user", "content": "Hello"}]}`)}`,
  ].join('\n')
}

// curlGemini 是 Gemini generateContent 请求
export function curlGemini(input: SnippetInput) {
  return [
    `curl ${posixQuote(`${input.origin}/v1beta/models/${input.model}:generateContent`)} \\`,
    `  -H ${posixQuote('x-goog-api-key: ' + input.key)} \\`,
    '  -H "Content-Type: application/json" \\',
    `  -d '{"contents": [{"role": "user", "parts": [{"text": "Hello"}]}]}'`,
  ].join('\n')
}
