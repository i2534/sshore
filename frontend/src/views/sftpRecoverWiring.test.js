// SFTP 连接失效自愈的行为测试（迁移自原源码正则接线测试）：
// 直接执行 useSftpConnection 验证探活三态、超时兜底、幂等重连、无 pendingPath、
// 切主机中止以及 remoteOpFailed 永不 reject。
import { describe, it, expect, vi, afterEach } from 'vitest'
import { ref, reactive } from 'vue'
import { readFileSync } from 'node:fs'
import { useSftpConnection } from '../composables/useSftpConnection'
import * as sel from '../utils/selection'

const overlay = readFileSync(new URL('../components/SearchOverlay.vue', import.meta.url), 'utf8')
const sftp = readFileSync(new URL('./SftpView.vue', import.meta.url), 'utf8')

function createConnHarness(overrides = {}) {
  const host = ref(overrides.host ?? 'h1')
  const connected = ref(overrides.connected ?? true)
  const pendingPath = ref(overrides.pendingPath ?? '')
  const pendingHome = ref(overrides.pendingHome ?? false)
  const remotePath = ref(overrides.remotePath ?? '/')
  const remoteItems = ref(overrides.remoteItems ?? [{ name: 'a.txt' }])
  const remoteSelection = reactive(sel.createSelection())
  const remoteLoading = ref(false)
  const transfers = ref([])
  const logs = []
  const err = vi.fn(async (e) => { logs.push(['error', String(e)]) })
  const warn = vi.fn(async (m) => { logs.push(['warn', String(m)]) })
  const info = vi.fn(async (m) => { logs.push(['info', String(m)]) })
  const sftpui = {
    loaded: true,
    load: vi.fn(async () => {}),
    lastPathFor: vi.fn(() => ''),
    ...overrides.sftpui,
  }
  const locations = {
    addRemoteRecent: vi.fn(async () => {}),
    ...overrides.locations,
  }
  const bindings = {
    SftpConnect: vi.fn(async () => {}),
    SftpDisconnect: vi.fn(async () => {}),
    SftpConnected: vi.fn(async () => true),
    SftpHome: vi.fn(async () => '/home/u'),
    SftpProbe: vi.fn(async () => true),
    ...overrides.bindings,
  }
  const fetchRemote = overrides.fetchRemote ?? vi.fn(async () => [])
  const loadRemote = overrides.loadRemote ?? vi.fn(async () => {})
  const bumpRemoteSeq = vi.fn()
  const conn = useSftpConnection({
    host, connected, pendingPath, pendingHome,
    remotePath, remoteItems, remoteSelection, remoteLoading,
    transfers, sftpui, locations, sel,
    abortPendingForHost: vi.fn(),
    fetchRemote, loadRemote, bumpRemoteSeq,
    err, warn, info, bindings,
    probeTimeoutMs: overrides.probeTimeoutMs ?? 15000,
  })
  return { conn, host, connected, pendingPath, pendingHome, remotePath, remoteItems, remoteSelection, logs, err, warn, info, sftpui, locations, bindings, fetchRemote, loadRemote }
}

describe('useSftpConnection 自愈行为测试', () => {
  afterEach(() => { vi.useRealTimers() })

  it('probeTimed 返回三态：ok / lost / 抛错→unknown / 超时→unknown，且记录 info 耗时日志', async () => {
    const okH = createConnHarness({ bindings: { SftpProbe: vi.fn(async () => true) } })
    expect(await okH.conn.probeTimed('h1')).toBe('ok')
    expect(okH.info).toHaveBeenCalledWith(expect.stringContaining('探活耗时'))

    const lostH = createConnHarness({ bindings: { SftpProbe: vi.fn(async () => false) } })
    expect(await lostH.conn.probeTimed('h1')).toBe('lost')

    const errH = createConnHarness({ bindings: { SftpProbe: vi.fn(async () => { throw new Error('boom') }) } })
    expect(await errH.conn.probeTimed('h1')).toBe('unknown')

    vi.useFakeTimers()
    const slowH = createConnHarness({
      probeTimeoutMs: 50,
      bindings: { SftpProbe: vi.fn(() => new Promise(() => {})) },
    })
    const p = slowH.conn.probeTimed('h1')
    await vi.advanceTimersByTimeAsync(60)
    expect(await p).toBe('unknown')
  })

  it('verifyRemote：仅 state === lost 时触发重连，ok/unknown/未连接早退都不重连', async () => {
    const discH = createConnHarness({ connected: false, bindings: { SftpProbe: vi.fn(async () => false) } })
    await discH.conn.verifyRemote('h1')
    expect(discH.bindings.SftpProbe).not.toHaveBeenCalled()

    const unkH = createConnHarness({ bindings: { SftpProbe: vi.fn(async () => { throw new Error('probe fail') }) } })
    await unkH.conn.verifyRemote('h1')
    expect(unkH.bindings.SftpDisconnect).not.toHaveBeenCalled()

    const lostH = createConnHarness({ bindings: { SftpProbe: vi.fn(async () => false) } })
    await lostH.conn.verifyRemote('h1')
    expect(lostH.bindings.SftpDisconnect).toHaveBeenCalledWith('h1')
    expect(lostH.bindings.SftpConnect).toHaveBeenCalledWith('h1')
    expect(lostH.warn).toHaveBeenCalledWith('远端连接已失效（主机休眠或网络中断），正在重连…')
    expect(lostH.info).toHaveBeenCalledWith('已重新连接 h1')
    expect(lostH.conn.isProbing()).toBe(false)
    expect(lostH.conn.isRecovering()).toBe(false)
  })

  it('recoverConnection：重连时不把记忆路径塞进 pendingPath，且切主机时静默早退', async () => {
    const h = createConnHarness({
      sftpui: { loaded: true, load: vi.fn(async () => {}), lastPathFor: vi.fn(() => '/stale/dir') },
      fetchRemote: vi.fn(async (dir) => {
        if (dir === '/stale/dir') throw new Error('ENOENT')
        return []
      }),
    })
    await h.conn.recoverConnection('h1')
    expect(h.remotePath.value).toBe('/home/u')
    expect(h.warn).toHaveBeenCalledWith('上次的远程目录 /stale/dir 已不可用，已回到 /home/u')

    // 断开 await 期间切主机：不清空新主机状态，也不记「重连失败」
    let resolveDisc
    const sw = createConnHarness({
      bindings: { SftpDisconnect: vi.fn(() => new Promise((r) => { resolveDisc = r })) },
    })
    const p = sw.conn.recoverConnection('h1')
    await Promise.resolve()
    sw.host.value = 'h2'
    resolveDisc()
    await p
    expect(sw.bindings.SftpConnect).not.toHaveBeenCalled()
    expect(sw.err).not.toHaveBeenCalledWith(expect.stringContaining('重连失败'))
  })

  it('remoteOpFailed：先记原文再复核，即使日志与探针都抛错也绝不 reject', async () => {
    const order = []
    const h = createConnHarness({
      bindings: { SftpProbe: vi.fn(async () => { order.push('probe'); return true }) },
    })
    h.err.mockImplementation(async () => { order.push('err') })
    await h.conn.remoteOpFailed(new Error('net down'), 'h1')
    expect(order).toEqual(['err', 'probe'])

    // 两级兜错：err 与 probe 都抛异常时仍 resolve
    h.err.mockRejectedValue(new Error('log broken'))
    h.bindings.SftpProbe.mockRejectedValue(new Error('probe broken'))
    await expect(h.conn.remoteOpFailed(new Error('boom'), 'h1')).resolves.toBeUndefined()
  })

  it('SearchOverlay 仅在 remote 作用域向 SftpView 冒泡 failed', () => {
    expect(overlay).toMatch(/defineEmits\(\[[^\]]*'failed'[^\]]*\]\)/)
    expect(overlay).toContain("if (props.scope === 'remote') emit('failed', e)")
    expect(sftp).toContain('@failed="remoteOpFailed"')
  })
})
