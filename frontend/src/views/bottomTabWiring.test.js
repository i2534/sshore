import { describe, it, expect } from 'vitest'
import { readFileSync } from 'node:fs'
import { createSSRApp, h } from 'vue'
import { renderToString } from '@vue/server-renderer'
import TransferQueue from '../components/TransferQueue.vue'

const sftp = readFileSync(new URL('./SftpView.vue', import.meta.url), 'utf8')
const tq = readFileSync(new URL('../components/TransferQueue.vue', import.meta.url), 'utf8')
const lp = readFileSync(new URL('../components/LogPanel.vue', import.meta.url), 'utf8')
const logs = readFileSync(new URL('../stores/logs.js', import.meta.url), 'utf8')

describe('N3 底部传输/日志合并为 Tab', () => {
  it('只有一个 splitter 与 logHeight，TransferQueue/LogPanel 同处 bottompane', () => {
    expect((sftp.match(/data-role="log-splitter"/g) || []).length).toBe(1)
    expect(sftp).toContain('class="bottompane ui-panel"')
    const pane = sftp.slice(sftp.indexOf('class="bottompane'), sftp.indexOf('<!-- 菜单矩阵'))
    expect(pane).toContain('<TransferQueue')
    expect(pane).toContain('<LogPanel')
    expect(pane).toContain('role="tablist"')
    expect(pane).toContain('data-tab="transfer"')
    expect(pane).toContain('data-tab="log"')
    expect(pane).toContain('runningTransferCount')
    expect(pane).toContain('failedTransferCount')
  })
  it('自动切换：传输入队/进度切传输，日志 seq 变化切日志，手动切换取消待执行切换', () => {
    expect(sftp).toContain("watch(() => transfers.value.length, () => requestBottomTab('transfer'))")
    expect(sftp).toContain("watch(() => logStore.seq")
    expect(sftp).toContain("requestBottomTab('transfer')")
    expect(sftp).toContain("requestBottomTab('log')")
    expect(sftp).toContain('function selectBottomTab(tab)')
    expect(sftp).toContain('shouldReplacePending')
    expect(sftp).toContain('isTransferSummaryLog')
    // 传输进行中不让日志抢占
    expect(sftp).toContain('if (runningTransferCount.value) return')
  })
  it('TransferQueue 不再受 140px 限制，空态友好占位且新项自动滚到底', () => {
    expect(tq).not.toContain('max-height: 140px')
    expect(tq).toContain('height: 100%')
    expect(tq).toContain('暂无传输记录')
    expect(tq).toContain("watch(() => props.transfers.length")
    expect(tq).toContain('queueEl.value.scrollTop = queueEl.value.scrollHeight')
  })
  it('空态渲染友好占位（SSR 真渲染）', async () => {
    const html = await renderToString(createSSRApp({ render: () => h(TransferQueue, { transfers: [], now: 1000 }) }))
    expect(html).toContain('暂无传输记录')
  })
})

describe('M18 日志上限后自动滚动', () => {
  it('logs store 有单调 seq，add/clear 都递增', () => {
    expect(logs).toContain('seq: 0')
    expect((logs.match(/this\.seq\+\+/g) || []).length).toBe(2)
  })
  it('LogPanel 监听最新一条引用而非 length，切回 Tab 强制回到底', () => {
    expect(lp).not.toContain('watch(() => visibleLogs.value.length')
    expect(lp).toContain('visibleLogs.value[visibleLogs.value.length - 1]')
    expect(lp).toContain("watch(() => props.active")
    expect(lp).toContain('active: { type: Boolean, default: true }')
  })
})
