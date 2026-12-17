import { describe, it, expect } from 'vitest'
import { sourceLabels, logSourceTexts, logMatches } from './logfilter'

describe('日志来源过滤（名称 / 主机 / id）', () => {
  const rules = [
    { id: 'rule-111111111111111111111111111111', name: 'prod-conf', host: 'web-01' },
    { id: 'rule-222222222222222222222222222222', name: 'db-backup', host: 'db-02' },
  ]
  const labels = sourceLabels(rules)
  const entry = { source_id: rules[0].id, source_type: 'sync', level: 'info', message: 'ok' }

  it('按规则名匹配（用户输入的是名称，不是 32 位 id）', () => {
    expect(logMatches(entry, { source: 'prod-conf' }, labels)).toBe(true)
    expect(logMatches(entry, { source: 'PROD' }, labels)).toBe(true) // 大小写不敏感
    expect(logMatches(entry, { source: 'db-backup' }, labels)).toBe(false)
  })

  it('按主机匹配', () => {
    expect(logMatches(entry, { source: 'web-01' }, labels)).toBe(true)
    expect(logMatches(entry, { source: 'db-02' }, labels)).toBe(false)
  })

  it('按 source_id 匹配（SFTP 后端日志 source_id 就是主机；无规则元信息也能命中）', () => {
    expect(logMatches(entry, { source: rules[0].id }, labels)).toBe(true)
    expect(logMatches(entry, { source: 'rule-1111' }, labels)).toBe(true)
    expect(logMatches({ source_id: 'web-01' }, { source: 'web-01' }, {})).toBe(true)
  })

  it('空查询不过滤；级别为附加条件；不匹配 message 文本', () => {
    expect(logMatches(entry, { source: '' }, labels)).toBe(true)
    expect(logMatches(entry, { source: '   ' }, labels)).toBe(true)
    expect(logMatches(entry, { source: 'prod', level: 'error' }, labels)).toBe(false)
    expect(logMatches(entry, { source: 'prod', level: 'info' }, labels)).toBe(true)
    expect(logMatches({ ...entry, message: 'prod-conf' }, { source: 'message-only' }, labels)).toBe(false)
  })

  it('logSourceTexts 去重/去空，缺元信息时退回 source_id', () => {
    expect(logSourceTexts(entry, labels)).toEqual([rules[0].id, 'prod-conf', 'web-01'])
    expect(logSourceTexts({ source_id: 'sftp' }, {})).toEqual(['sftp'])
    expect(logMatches(null, { source: 'x' }, labels)).toBe(false)
  })
})
