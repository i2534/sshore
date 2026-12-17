// 日志来源过滤的纯函数：在 LogPanel 侧按「来源名称 / 主机 / source_id」匹配，
// 不依赖全局唯一过滤器，便于按视图（forward/sync/sftp）隔离状态与单测。

// items 是视图传入的规则列表（tunnel 或 sync rule），每项至少有 id；可能有 name/host。
export function sourceLabels(items) {
  const map = {}
  for (const it of items || []) {
    if (!it || !it.id) continue
    map[String(it.id)] = { name: it.name || '', host: it.host || '' }
  }
  return map
}

// 一条日志可被匹配的文本：source_id 本身、对应规则的名称、对应规则的主机。
// 找不到规则元信息时退回 source_id（SFTP 后端日志的 source_id 就是主机名）。
export function logSourceTexts(entry, labels) {
  const id = entry && entry.source_id != null ? String(entry.source_id) : ''
  const meta = labels && labels[id]
  return [id, meta && meta.name, meta && meta.host].filter((v) => v != null && String(v) !== '').map(String)
}

// 子串、大小写不敏感匹配；空查询/空级别均视为不过滤。
export function logMatches(entry, filter, labels) {
  if (!entry) return false
  const f = filter || {}
  const level = f.level || ''
  if (level && entry.level !== level) return false
  const q = String(f.source == null ? '' : f.source).trim().toLowerCase()
  if (!q) return true
  return logSourceTexts(entry, labels).some((text) => text.toLowerCase().includes(q))
}
