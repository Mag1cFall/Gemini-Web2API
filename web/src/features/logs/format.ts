import type { RequestUsage } from '@/features/requests/types'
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

// averageSpeed 按首块之后收到的 token 与首块之后的耗时计算输出速度，整段输出都在首块到齐时不显示速度
export function averageSpeed(
  usage: RequestUsage | undefined,
  firstEventMs: number | undefined,
  durationMs: number,
): number | undefined {
  const tokens = usage?.after_first_tokens ?? 0
  if (tokens <= 0 || firstEventMs === undefined || firstEventMs <= 0) return undefined
  const seconds = (durationMs - firstEventMs) / 1000
  if (seconds <= 0) return undefined
  return tokens / seconds
}
