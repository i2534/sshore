// LogPanel 过滤语义：按规则名/主机/id 匹配，并按视图 scope 隔离过滤状态。
import { describe, it, expect, beforeEach } from 'vitest'
import { createSSRApp, h } from 'vue'
import { renderToString } from '@vue/server-renderer'
import { createPinia, setActivePinia } from 'pinia'
import { readFileSync } from 'node:fs'
import LogPanel from './LogPanel.vue'
import { useLogStore } from '../stores/logs'

const rules = [
  { id: 'rule-a-0000000000000000000000000000', name: 'prod-conf', host: 'web-01' },
  { id: 'rule-b-1111111111111111111111111111', name: 'db-backup', host: 'db-02' },
]

function setup() {
  const pinia = createPinia()
  setActivePinia(pinia)
  const s = useLogStore()
  s.add({ source_id: rules[0].id, source_type: 'sync', level: 'info', message: 'prod-log-line' })
  s.add({ source_id: rules[1].id, source_type: 'sync', level: 'error', message: 'db-log-line' })
  s.add({ source_id: 'web-01', source_type: 'sftp', level: 'info', message: 'sftp-host-line' })
  return { pinia, s }
}

async function renderPanel(pinia, props) {
  return renderToString(createSSRApp({ render: () => h(LogPanel, props) }).use(pinia))
}

describe('LogPanel 过滤语义与隔离', () => {
  beforeEach(() => setActivePinia(createPinia()))

  it('按规则名过滤（用户输入名称，不是 32 位 id）', async () => {
    const { pinia, s } = setup()
    s.setFilterSource('sync', 'prod-conf')
    const html = await renderPanel(pinia, { tunnels: rules, sourceTypes: ['sync', 'system'], scope: 'sync' })
    expect(html).toContain('prod-log-line')
    expect(html).not.toContain('db-log-line')
  })

  it('按主机/SFTP source_id 过滤', async () => {
    const { pinia, s } = setup()
    s.setFilterSource('sftp', 'web-01')
    const html = await renderPanel(pinia, { sourceTypes: ['sftp', 'system'], scope: 'sftp' })
    expect(html).toContain('sftp-host-line')
    expect(html).not.toContain('prod-log-line')
  })

  it('视图过滤状态隔离：转发页设过滤不影响同步页/SFTP 页', async () => {
    const { pinia, s } = setup()
    s.setFilterSource('forward', 'not-matching-anything')
    const html = await renderPanel(pinia, { tunnels: rules, sourceTypes: ['sync', 'system'], scope: 'sync' })
    // sync 面板的过滤为空 ⇒ 两条 sync 日志都可见；不会被 forward 的过滤串台滤空
    expect(html).toContain('prod-log-line')
    expect(html).toContain('db-log-line')
    expect(s.sourceFor('forward')).toBe('not-matching-anything')
    expect(s.sourceFor('sync')).toBe('')
  })

  it('按级别过滤与 scope 组合生效', async () => {
    const { pinia, s } = setup()
    s.setFilterLevel('sync', 'error')
    const html = await renderPanel(pinia, { tunnels: rules, sourceTypes: ['sync', 'system'], scope: 'sync' })
    expect(html).not.toContain('prod-log-line')
    expect(html).toContain('db-log-line')
  })

  it('三个视图各传独立 scope，RuleCard/SyncCard 的「日志」按钮写同一 scope（不串台）', () => {
    const view = (f) => readFileSync(new URL('../views/' + f, import.meta.url), 'utf8')
    expect(view('ForwardView.vue')).toContain('scope="forward"')
    expect(view('ForwardView.vue')).toContain('log-scope="forward"')
    expect(view('SyncView.vue')).toContain('scope="sync"')
    expect(view('SyncView.vue')).toContain('log-scope="sync"')
    expect(view('SftpView.vue')).toContain('scope="sftp"')
  })
})
