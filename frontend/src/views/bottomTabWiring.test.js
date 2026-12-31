// @vitest-environment happy-dom
// 底部传输 / 日志 Tab 的行为测试（迁移自原源码正则接线测试）：
// 使用 @vue/test-utils + Pinia + fake timers 真实驱动 useSftpTransfers 的自动切 Tab、
// 防抖、传输中不抢占与手动取消逻辑。
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { ref, reactive, nextTick } from 'vue'
import { readFileSync } from 'node:fs'
import { join } from 'node:path'
import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { useLogStore } from '../stores/logs'
import { useSftpTransfers } from '../composables/useSftpTransfers'
import { BOTTOM_TAB_DEBOUNCE_MS } from '../utils/bottomtab'
import * as sel from '../utils/selection'
import TransferQueue from '../components/TransferQueue.vue'

const sftp = readFileSync(join(import.meta.dirname, 'SftpView.vue'), 'utf8')
const lp = readFileSync(join(import.meta.dirname, '../components/LogPanel.vue'), 'utf8')

function createTransfersHarness() {
  const logStore = useLogStore()
  const api = useSftpTransfers({
    host: ref('h1'),
    connected: ref(true),
    localSelection: reactive(sel.createSelection()),
    remoteSelection: reactive(sel.createSelection()),
    visibleLocalItems: ref([]),
    visibleRemoteItems: ref([]),
    visibleFor: () => [],
    hiddenSelectedCount: () => 0,
    loadLocal: vi.fn(async () => {}),
    loadRemote: vi.fn(async () => {}),
    remoteOpFailed: vi.fn(async () => {}),
    logStore,
    sel,
    err: vi.fn(async () => {}),
    bindings: {
      SftpGet: vi.fn(async () => {}),
      SftpGetDir: vi.fn(async () => {}),
      SftpPut: vi.fn(async () => {}),
      SftpPutRecursive: vi.fn(async () => {}),
      SftpTransferCancel: vi.fn(async () => true),
      DeleteLocal: vi.fn(async () => {}),
      SftpRemove: vi.fn(async () => {}),
    },
  })
  return { api, logStore }
}

describe('N3 底部传输/日志 Tab 行为测试', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.useFakeTimers()
  })
  afterEach(() => {
    vi.useRealTimers()
  })

  it('传输入队切传输，日志到达切日志；传输进行中或汇总日志不抢占', async () => {
    const { api, logStore } = createTransfersHarness()
    expect(api.bottomTab.value).toBe('transfer')

    // 空闲时来普通日志 → 切到 log
    logStore.add({ source_type: 'sftp', source_id: 'h1', level: 'error', message: 'connect failed', ts: new Date().toISOString() })
    await nextTick()
    vi.advanceTimersByTime(BOTTOM_TAB_DEBOUNCE_MS)
    expect(api.bottomTab.value).toBe('log')

    // 新传输入队 → 切回 transfer
    api.transfers.value.push({ id: 't1', name: 'a.txt', status: '处理中' })
    await nextTick()
    vi.advanceTimersByTime(BOTTOM_TAB_DEBOUNCE_MS)
    expect(api.bottomTab.value).toBe('transfer')

    // 传输进行中来日志 → 不得抢占
    logStore.add({ source_type: 'sftp', source_id: 'h1', level: 'warn', message: 'slow link', ts: new Date().toISOString() })
    await nextTick()
    vi.advanceTimersByTime(BOTTOM_TAB_DEBOUNCE_MS)
    expect(api.bottomTab.value).toBe('transfer')

    // 结束后若来的是汇总日志，也不抢占
    api.transfers.value[0].status = '完成'
    logStore.add({ source_type: 'sftp', source_id: 'h1', level: 'info', message: '批量download 1 项：成功 1 跳过 0 失败 0', ts: new Date().toISOString() })
    await nextTick()
    vi.advanceTimersByTime(BOTTOM_TAB_DEBOUNCE_MS)
    expect(api.bottomTab.value).toBe('transfer')
  })

  it('手动切换会立即生效并取消待执行的自动切换', () => {
    const { api } = createTransfersHarness()
    api.requestBottomTab('log')
    api.selectBottomTab('transfer')
    vi.advanceTimersByTime(BOTTOM_TAB_DEBOUNCE_MS * 2)
    expect(api.bottomTab.value).toBe('transfer')
  })

  it('TransferQueue 空态真渲染友好占位', () => {
    const wrapper = mount(TransferQueue, { props: { transfers: [], now: 1000 } })
    expect(wrapper.text()).toContain('暂无传输记录')
  })

  it('SftpView 只有一个 splitter 且 TransferQueue/LogPanel 同处 bottompane', () => {
    expect((sftp.match(/data-role="log-splitter"/g) || []).length).toBe(1)
    const pane = sftp.slice(sftp.indexOf('class="bottompane'), sftp.indexOf('<!-- 菜单矩阵'))
    expect(pane).toContain('<TransferQueue')
    expect(pane).toContain('<LogPanel')
    expect(pane).toContain('role="tablist"')
    expect(pane).toContain('data-tab="transfer"')
    expect(pane).toContain('data-tab="log"')
  })
})

describe('M18 日志上限后自动滚动', () => {
  it('logs store 的 seq 在 add/clear 时单调递增', () => {
    const store = useLogStore()
    expect(store.seq).toBe(0)
    store.add({ level: 'info', message: 'a', ts: '' })
    expect(store.seq).toBe(1)
    store.clear()
    expect(store.seq).toBe(2)
  })

  it('LogPanel 监听最新一条引用而非 length，切回 Tab 强制回到底', () => {
    expect(lp).not.toContain('watch(() => visibleLogs.value.length')
    expect(lp).toContain('visibleLogs.value[visibleLogs.value.length - 1]')
    expect(lp).toContain('watch(() => props.active')
  })
})
