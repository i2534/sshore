import { describe, it, expect, beforeEach } from 'vitest'
import { setActivePinia, createPinia } from 'pinia'
import { useLogStore } from './logs'

describe('log store ring buffer', () => {
  beforeEach(() => setActivePinia(createPinia()))

  it('caps entries at cap', () => {
    const s = useLogStore()
    s.cap = 3
    for (let i = 0; i < 5; i++) s.add({ source_id: String(i), level: 'info', message: 'm' })
    expect(s.logs.length).toBe(3)
    expect(s.logs[0].source_id).toBe('2')
  })

  it('filters by source and level', () => {
    const s = useLogStore()
    s.add({ source_id: 'a', level: 'info', message: 'x' })
    s.add({ source_id: 'b', level: 'error', message: 'y' })
    s.filterSource = 'a'
    expect(s.filtered.length).toBe(1)
    s.filterSource = ''
    s.filterLevel = 'error'
    expect(s.filtered.length).toBe(1)
  })

  it('按视图 scope 隔离过滤状态：转发页的过滤不影响同步页/SFTP 页', () => {
    const s = useLogStore()
    s.setFilterSource('forward', 'tun-1')
    s.setFilterLevel('forward', 'error')
    s.setFilterSource('sync', 'rule-1')
    expect(s.sourceFor('forward')).toBe('tun-1')
    expect(s.levelFor('forward')).toBe('error')
    expect(s.sourceFor('sync')).toBe('rule-1')
    expect(s.levelFor('sync')).toBe('')
    expect(s.sourceFor('sftp')).toBe('')
    // 无 scope 的旧调用仍走 legacy 字段
    s.setFilterSource('', 'legacy')
    expect(s.filterSource).toBe('legacy')
    expect(s.sourceFor('sftp')).toBe('')
    // toggle 基于本 scope 的当前值，不串台
    s.toggleFilterSource('sync', 'rule-1')
    expect(s.sourceFor('sync')).toBe('')
    expect(s.sourceFor('forward')).toBe('tun-1')
  })

  it('seq 单调递增：满 cap 后 length 恒定但 seq 仍变化（M18）', () => {
    const s = useLogStore()
    s.cap = 2
    for (let i = 0; i < 4; i++) s.add({ source_id: String(i), level: 'info', message: 'm' })
    expect(s.logs.length).toBe(2)
    expect(s.seq).toBe(4)
    s.clear()
    expect(s.seq).toBe(5)
  })

  it('clear empties logs', () => {
    const s = useLogStore()
    s.add({ source_id: 'a', level: 'info', message: 'x' })
    s.clear()
    expect(s.logs.length).toBe(0)
  })
})
