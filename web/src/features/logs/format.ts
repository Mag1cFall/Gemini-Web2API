import type { RequestInfo } from '@/features/requests/types'
import { fill, serverText } from '@/lib/i18n'

// timeFormat 是时间线与实时日志行的 24 小时制时分秒
export const timeFormat = new Intl.DateTimeFormat('en-GB', {
  hour: '2-digit',
  minute: '2-digit',
  second: '2-digit',
  hour12: false,
})

// ReasonMessages 是请求卡片与换号经过中摘要错误所需的文案键
export interface ReasonMessages {
  modelUnavailable: string
  codeOverloaded: string
  codeRateLimit: string
  codeAuthRequired: string
  codeSessionLost: string
  codeIpRestricted: string
  codeModelUnavailable: string
  codeHistoryMismatch: string
  codeAttachmentFailed: string
  codeUpstreamFailed: string
}

// bardCodeKeys 把 Gemini Web BardErrorInfo 错误码映射到用户可读的文案键，与官网状态码表一致
const bardCodeKeys: Readonly<Record<number, keyof Omit<ReasonMessages, 'modelUnavailable'>>> = {
  1004: 'codeOverloaded',
  1013: 'codeOverloaded',
  1016: 'codeAuthRequired',
  1030: 'codeRateLimit',
  1031: 'codeRateLimit',
  1033: 'codeAuthRequired',
  1036: 'codeRateLimit',
  1037: 'codeRateLimit',
  1050: 'codeHistoryMismatch',
  1052: 'codeModelUnavailable',
  1060: 'codeIpRestricted',
  1061: 'codeModelUnavailable',
  1068: 'codeRateLimit',
  1075: 'codeRateLimit',
  1087: 'codeRateLimit',
  1088: 'codeOverloaded',
  1095: 'codeRateLimit',
  1096: 'codeOverloaded',
  1097: 'codeSessionLost',
  1099: 'codeOverloaded',
  1100: 'codeAttachmentFailed',
  1152: 'codeUpstreamFailed',
  1155: 'codeOverloaded',
  1156: 'codeSessionLost',
  1157: 'codeSessionLost',
  1159: 'codeRateLimit',
  1173: 'codeRateLimit',
  1185: 'codeUpstreamFailed',
  1186: 'codeOverloaded',
  1207: 'codeOverloaded',
  1208: 'codeOverloaded',
  1209: 'codeOverloaded',
  1211: 'codeOverloaded',
}

// cardReason 把请求错误与换号原因提炼为卡片正面的简短可读文案，长模型列表与原始错误码留在展开详情中
export function cardReason(raw: string, messages: ReasonMessages): string {
  const unavailable = /^model "([^"]+)" is unavailable;\s*available models:/i.exec(raw.trim())
  if (unavailable?.[1]) {
    return fill(messages.modelUnavailable, { model: unavailable[1] })
  }
  const codeOnly = /(?:Gemini Web 返回错误码|Gemini Web returned error code)\s+(\d{3,4})/i.exec(raw)
  if (codeOnly?.[1]) {
    const key = bardCodeKeys[Number(codeOnly[1])]
    return key ? messages[key] : messages.codeUpstreamFailed
  }
  const translated = serverText(raw)
  const trailingCode = /\s*\((\d{3,4})\)\s*$/.exec(translated)
  if (trailingCode?.[1] && Number(trailingCode[1]) in bardCodeKeys) {
    return translated.slice(0, trailingCode.index).trim()
  }
  return translated
}

// 仅使用上游正文首末快照，不根据旧版请求用量和总耗时推算速度。
export function upstreamTextStats(
  request: Pick<RequestInfo, 'state' | 'duration_ms' | 'upstream_text'>,
) {
  const sample = request.upstream_text
  if (!sample || request.state !== 'completed') return undefined
  const { first_ms, last_ms, after_first_estimated_tokens, after_first_bytes } = sample
  if (first_ms < 0 || last_ms < first_ms || last_ms > request.duration_ms) return undefined
  const seconds = sample.span_us / 1_000_000
  const measurable = last_ms > first_ms && sample.span_us >= 1000 && after_first_bytes > 0
  return {
    firstMs: first_ms,
    tailMs: request.duration_ms - last_ms,
    bytesPerSecond: measurable ? after_first_bytes / seconds : undefined,
    tokensPerSecond:
      measurable && after_first_estimated_tokens > 0
        ? after_first_estimated_tokens / seconds
        : undefined,
  }
}
