import { describe, it, expect } from 'vitest'
import { shouldReplacePending, isTransferSummaryLog, BOTTOM_TAB_PRIORITY } from './bottomtab'

describe('bottomtab 自动切换决策', () => {
  it('传输优先级高于日志，同一窗口内传输压过日志', () => {
    expect(BOTTOM_TAB_PRIORITY.transfer).toBeGreaterThan(BOTTOM_TAB_PRIORITY.log)
    expect(shouldReplacePending({ tab: 'log' }, { tab: 'transfer' })).toBe(true)
  })
  it('日志不压过已挂起的传输切换', () => {
    expect(shouldReplacePending({ tab: 'transfer' }, { tab: 'log' })).toBe(false)
  })
  it('无挂起时任意切换都接受，同 Tab 不重复排队', () => {
    expect(shouldReplacePending(null, { tab: 'log' })).toBe(true)
    expect(shouldReplacePending({ tab: 'log' }, { tab: 'log' })).toBe(false)
  })
  it('传输汇总日志不算独立日志活动', () => {
    expect(isTransferSummaryLog('批量download 2 项：成功 2')).toBe(true)
    expect(isTransferSummaryLog('连接已断开')).toBe(false)
  })
})
