// SFTP 启动恢复 / 落点决策 / 失效回落的行为测试（迁移自原源码正则接线测试）：
// 直接执行 useSftpConnection 的 connect() / syncConnection() 验证所有关键语义。
import { describe, it, expect, vi } from 'vitest'
import { ref, reactive } from 'vue'
import { readFileSync } from 'node:fs'
import { useSftpConnection } from '../composables/useSftpConnection'
import * as sel from '../utils/selection'

const src = readFileSync(new URL('./SftpView.vue', import.meta.url), 'utf8')

function makeHarness(overrides = {}) {
  const host = ref(overrides.host ?? 'h1')
  const connected = ref(overrides.connected ?? false)
  const pendingPath = ref(overrides.pendingPath ?? '')
  const pendingHome = ref(overrides.pendingHome ?? false)
  const remotePath = ref('/')
  const remoteItems = ref([])
  const remoteSelection = reactive(sel.createSelection())
  const remoteLoading = ref(false)
  const err = vi.fn(async () => {})
  const warn = vi.fn(async () => {})
  const info = vi.fn(async () => {})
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
  const conn = useSftpConnection({
    host, connected, pendingPath, pendingHome,
    remotePath, remoteItems, remoteSelection, remoteLoading,
    transfers: ref([]), sftpui, locations, sel,
    abortPendingForHost: vi.fn(),
    fetchRemote, loadRemote, bumpRemoteSeq: vi.fn(),
    err, warn, info, bindings,
  })
  return { conn, host, connected, pendingPath, pendingHome, remotePath, err, warn, info, sftpui, locations, bindings, fetchRemote, loadRemote }
}

describe('useSftpConnection 启动恢复 / 落点决策 / 失效回落', () => {
  it('onMounted 顺序硬约束：locations.load → sftpui.load → Cwd → loadLocal', () => {
    const body = src.match(/onMounted\(async \(\) => \{([\s\S]*?)\n\}\)/)[1]
    const i = (s) => body.indexOf(s)
    expect(i('await locations.load()')).toBeGreaterThan(-1)
    expect(i('await sftpui.load()')).toBeGreaterThan(i('await locations.load()'))
    expect(i('await Cwd()')).toBeGreaterThan(i('await sftpui.load()'))
    expect(i('await loadLocal()')).toBeGreaterThan(i('await Cwd()'))
  })

  it('connect：记忆路径失效回落 home（级别 warn），显式 pendingPath 失败不回落且清标志', async () => {
    const mem = makeHarness({
      sftpui: { loaded: true, load: vi.fn(async () => {}), lastPathFor: vi.fn(() => '/gone') },
      fetchRemote: vi.fn(async (p) => { if (p === '/gone') throw new Error('ENOENT'); return [] }),
    })
    await mem.conn.connect()
    expect(mem.connected.value).toBe(true)
    expect(mem.remotePath.value).toBe('/home/u')
    expect(mem.warn).toHaveBeenCalledWith('上次的远程目录 /gone 已不可用，已回到 /home/u')

    const exp = makeHarness({
      pendingPath: '/explicit-bad',
      pendingHome: true,
      bindings: { SftpConnect: vi.fn(async () => { throw new Error('auth fail') }) },
    })
    await exp.conn.connect()
    expect(exp.connected.value).toBe(false)
    expect(exp.pendingPath.value).toBe('')
    expect(exp.pendingHome.value).toBe(false)
    expect(exp.err).toHaveBeenCalled()
  })

  it('connect：addRemoteRecent 写盘失败不影响已连接状态', async () => {
    const h = makeHarness({
      locations: { addRemoteRecent: vi.fn(async () => { throw new Error('disk full') }) },
    })
    await h.conn.connect()
    expect(h.connected.value).toBe(true)
    expect(h.err).toHaveBeenCalled()
  })

  it('syncConnection：记忆路径失效且回落 home 也失败时，记录 e2、不提交 home、置 connected=false', async () => {
    const boom2 = new Error('home unreadable')
    const h = makeHarness({
      sftpui: { loaded: true, load: vi.fn(async () => {}), lastPathFor: vi.fn(() => '/gone') },
      fetchRemote: vi.fn(async (p) => { if (p === '/gone') throw new Error('ENOENT'); throw boom2 }),
    })
    await h.conn.syncConnection()
    expect(h.connected.value).toBe(false)
    expect(h.remotePath.value).toBe('/gone')
    expect(h.err).toHaveBeenCalledWith(boom2)
    expect(h.loadRemote).not.toHaveBeenCalled()
  })

  it('syncConnection：已连接分支真探活且不重置路径/不重载列表', async () => {
    const h = makeHarness({ connected: true, bindings: { SftpProbe: vi.fn(async () => true) } })
    h.remotePath.value = '/work'
    await h.conn.syncConnection()
    expect(h.bindings.SftpProbe).toHaveBeenCalledWith('h1')
    expect(h.bindings.SftpHome).not.toHaveBeenCalled()
    expect(h.loadRemote).not.toHaveBeenCalled()
    expect(h.remotePath.value).toBe('/work')
  })
})
