// 日志时间显示格式:HH:mm:ss(本地时区),完整日期通过 fmtLogFullTime 放在 tooltip。
// 输入为 RFC3339(Go 端 time.Now().Format)或 ISO(前端 new Date().toISOString())。
export function fmtLogTime(ts) {
  if (!ts) return ''
  const d = new Date(ts)
  if (isNaN(d.getTime())) return String(ts)
  const p = n => String(n).padStart(2, '0')
  return `${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`
}

// 完整日志时间戳:yyyy-MM-dd HH:mm:ss(本地时区),用于悬停提示。
export function fmtLogFullTime(ts) {
  if (!ts) return ''
  const d = new Date(ts)
  if (isNaN(d.getTime())) return String(ts)
  const p = n => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ` +
    `${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`
}
