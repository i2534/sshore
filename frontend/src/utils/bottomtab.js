// 底部 Tab 自动切换的纯决策（N3）：传输活动优先级高于日志活动；
// 同一防抖窗口内只保留最高优先级，手动切换由调用方直接设置并取消待执行切换。
export const BOTTOM_TAB_DEBOUNCE_MS = 200
export const BOTTOM_TAB_PRIORITY = { transfer: 2, log: 1 }

export function shouldReplacePending(pending, incoming) {
  if (!pending) return true
  if (pending.tab === incoming.tab) return false
  return (BOTTOM_TAB_PRIORITY[incoming.tab] || 0) > (BOTTOM_TAB_PRIORITY[pending.tab] || 0)
}

export function isTransferSummaryLog(message) {
  return typeof message === 'string' && message.startsWith('批量')
}
