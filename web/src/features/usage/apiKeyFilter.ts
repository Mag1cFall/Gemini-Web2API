// apiKeyMask 返回一条 API key 标识在用量页显示的掩码
export function apiKeyMask(id: string, labels?: Record<string, string>) {
  return labels?.[id] ?? '••••'
}

// ApiKeyFilterGroups 保存用量页按可见掩码归并后的 API key 筛选项
export interface ApiKeyFilterGroups {
  masks: string[]
  idsByMask: ReadonlyMap<string, string[]>
}

// groupApiKeysByMask 把候选与已选 API key 标识按可见掩码合并，候选掩码按 options 首次出现顺序排列
export function groupApiKeysByMask(
  options: readonly string[],
  selected: readonly string[],
  labels?: Record<string, string>,
): ApiKeyFilterGroups {
  const idsByMask = new Map<string, string[]>()
  const masks: string[] = []
  const seen = new Set<string>()
  const add = (id: string, trackOption: boolean) => {
    if (id === '' || seen.has(id)) return
    seen.add(id)
    const mask = apiKeyMask(id, labels)
    let group = idsByMask.get(mask)
    if (!group) {
      group = []
      idsByMask.set(mask, group)
      if (trackOption) masks.push(mask)
    }
    group.push(id)
  }
  for (const id of options) add(id, true)
  for (const id of selected) add(id, false)
  return { masks, idsByMask }
}

// selectedApiKeyMasks 返回已选 API key 标识覆盖的可见掩码列表，保留首次出现顺序
export function selectedApiKeyMasks(
  selected: readonly string[],
  labels?: Record<string, string>,
): string[] {
  const masks: string[] = []
  const seen = new Set<string>()
  for (const id of selected) {
    if (id === '') continue
    const mask = apiKeyMask(id, labels)
    if (seen.has(mask)) continue
    seen.add(mask)
    masks.push(mask)
  }
  return masks
}

// expandApiKeyMasks 把选中的可见掩码展开为对应的全部 API key 标识
export function expandApiKeyMasks(masks: readonly string[], groups: ApiKeyFilterGroups): string[] {
  const ids: string[] = []
  const seen = new Set<string>()
  for (const mask of masks) {
    for (const id of groups.idsByMask.get(mask) ?? []) {
      if (seen.has(id)) continue
      seen.add(id)
      ids.push(id)
    }
  }
  return ids
}
