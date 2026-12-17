// H8 / M9 前端行为测试（真实执行 SftpView script setup，断言绑定收到的真实参数与状态回滚）：
// 主机快照、切主机中止、探活/自愈主机守卫、导航失败回滚、名称校验、Windows 路径、目录冲突 UI。
import { describe, it, expect, beforeEach, vi } from 'vitest'
import { readFileSync } from 'node:fs'
import { setActivePinia, createPinia } from 'pinia'
import { runSetup } from './sfcHarness'
import { makeSftpEnv } from './sftpTestEnv'
import * as sel from '../utils/selection'
import { payloadFor, DRAG_MIME } from '../utils/dnd'
import { useLocationsStore } from '../stores/locations'
import * as App from '../../wailsjs/go/main/App'
import * as runtime from '../../wailsjs/runtime/runtime'

vi.mock('../../wailsjs/go/main/App', async () => (await import('./sftpMockBindings')).makeAppMock())
vi.mock('../../wailsjs/runtime/runtime', async () => (await import('./sftpMockBindings')).makeRuntimeMock())

const flush = () => new Promise((r) => setTimeout(r, 0))

const BASE_EXPOSE = [
  'host', 'remotePath', 'remoteItems', 'remoteSelection', 'remoteLoading', 'localPath', 'localItems',
  'localLoading', 'transfers', 'connected', 'pendingPath', 'pendingHome', 'dialog', 'conflict', 'menu',
  'dispatchTransfer', 'runBatch', 'removeSelected', 'renameItem', 'mkdirIn', 'uploadPicked',
  'onHostChange', 'disconnect', 'loadRemote', 'loadLocal', 'goRemote', 'goLocal', 'openRemote', 'openLocal',
  'openHit', 'search', 'verifyRemote', 'recoverConnection', 'syncConnection', 'onDialogOk', 'onDialogCancel',
  'openConfirm', 'openPrompt', 'onConflictConfirm', 'onConflictCancel', 'onKeydown', 'onMoveDrop',
  'handleSystemDrop', 'probeTimed', 'now',
  'toggleBookmark',
]

function mount(expose = BASE_EXPOSE) {
  const hooks = { mounted: [], unmounted: [], activated: [], deactivated: [] }
  const win = { innerWidth: 1000, innerHeight: 800, addEventListener() {}, removeEventListener() {} }
  const doc = { querySelector: () => null }
  const v = runSetup(new URL('./SftpView.vue', import.meta.url), makeSftpEnv({
    App, EventsOn: runtime.EventsOn, hooks, win, doc,
  }), expose)
  return { v, hooks }
}

const dragEvent = (pane, names) => ({
  dataTransfer: { getData: (t) => (t === DRAG_MIME ? payloadFor(pane, names) : '') },
})

beforeEach(() => {
  setActivePinia(createPinia())
  vi.clearAllMocks()
  App.ListHosts.mockResolvedValue(['A', 'B'])
  App.SftpHome.mockResolvedValue('/home')
  App.SftpConnect.mockResolvedValue(undefined)
  App.SftpList.mockResolvedValue([])
  App.ListLocal.mockResolvedValue([])
  App.SftpGet.mockResolvedValue(undefined)
  App.SftpPut.mockResolvedValue(undefined)
  App.SftpProbe.mockResolvedValue(true)
})

describe('H8 主机快照：远程绑定只用发起时主机', () => {
  it('dispatchTransfer 使用 rec.host，而不是实时 host.value', async () => {
    const { v } = mount(['host', 'connected', 'transfers', 'dispatchTransfer'])
    v.host.value = 'B'
    const rec = { id: 't1-0', host: 'A', direction: 'download', name: 'f', src: '/r/f', dst: '/l/f', status: '处理中', pending: false, startedAt: 0, resume: false, partPath: '' }
    await v.dispatchTransfer(rec)
    expect(App.SftpGet).toHaveBeenCalledWith('t1-0', 'A', '', '/r/f', '/l/f', false, '')
    // 当前主机是 B：不得把 B 误标为已连接
    expect(v.connected.value).toBe(false)
  })

  it('旧记录无 host：dispatchTransfer 兜底当前主机并写回 rec.host', async () => {
    const { v } = mount(['host', 'transfers', 'dispatchTransfer'])
    v.host.value = 'A'
    const rec = { id: 't2-0', direction: 'upload', name: 'f', src: '/l/f', dst: '/r/f', status: '处理中', pending: false, startedAt: 0, resume: false, partPath: '' }
    await v.dispatchTransfer(rec)
    expect(App.SftpPut).toHaveBeenCalledWith('t2-0', 'A', '', '/l/f', '/r/f', false, '')
    expect(rec.host).toBe('A')
  })

  it('runBatch 批量进行中切主机：中止剩余未派发项，绝不发往新主机', async () => {
    const { v } = mount(['host', 'remotePath', 'localPath', 'transfers', 'runBatch', 'onHostChange'])
    v.host.value = 'A'
    v.remotePath.value = '/r'
    v.localPath.value = '/l'
    let calls = 0
    App.SftpGet.mockImplementation(async (id, h) => {
      calls++
      // 第一项在飞期间用户切到 B
      v.host.value = 'B'
      v.onHostChange()
    })
    const out = await v.runBatch({
      direction: 'download', names: ['a', 'b'], sourceDir: '/r', targetDir: '/l',
      sourceItems: [{ name: 'a', isDir: false }, { name: 'b', isDir: false }],
      hiddenSelected: 0, existingNames: [],
    })
    expect(calls).toBe(1)
    expect(App.SftpGet).toHaveBeenCalledTimes(1)
    expect(App.SftpGet.mock.calls[0][1]).toBe('A')
    const second = v.transfers.value.find((t) => t.name === 'b')
    expect(second.status).toBe('取消')
    expect(second.reason).toContain('已切换主机')
    expect(out.cancelled).toBe(true)
  })

  it('runBatch 在派发循环里发现主机已变（未走 onHostChange）也会中止剩余项', async () => {
    const { v } = mount(['host', 'remotePath', 'localPath', 'transfers', 'runBatch'])
    v.host.value = 'A'
    v.remotePath.value = '/r'
    v.localPath.value = '/l'
    App.SftpGet.mockImplementation(async () => { v.host.value = 'B' })
    await v.runBatch({
      direction: 'download', names: ['a', 'b'], sourceDir: '/r', targetDir: '/l',
      sourceItems: [{ name: 'a' }, { name: 'b' }], hiddenSelected: 0, existingNames: [],
    })
    expect(App.SftpGet).toHaveBeenCalledTimes(1)
    expect(v.transfers.value.find((t) => t.name === 'b').status).toBe('取消')
  })

  it('removeSelected：确认框期间切主机则中止，不向新主机发删除', async () => {
    const { v } = mount(['host', 'remotePath', 'remoteSelection', 'transfers', 'removeSelected', 'onDialogOk'])
    v.host.value = 'A'
    v.remotePath.value = '/r'
    sel.single(v.remoteSelection, 'secret.txt')
    const p = v.removeSelected('remote')
    v.host.value = 'B'
    v.onDialogOk(true)
    await p
    expect(App.SftpRemoveRecursive).not.toHaveBeenCalled()
  })

  it('removeSelected：循环中用发起时主机 A，切主机后中止剩余项', async () => {
    const { v } = mount(['host', 'remotePath', 'remoteSelection', 'transfers', 'removeSelected', 'onDialogOk', 'onHostChange'])
    v.host.value = 'A'
    v.remotePath.value = '/r'
    sel.single(v.remoteSelection, 'a')
    sel.toggle(v.remoteSelection, 'b')
    App.SftpRemoveRecursive.mockImplementation(async (h) => { v.host.value = 'B'; v.onHostChange() })
    const p = v.removeSelected('remote')
    v.onDialogOk(true)
    await p
    expect(App.SftpRemoveRecursive).toHaveBeenCalledTimes(1)
    expect(App.SftpRemoveRecursive.mock.calls[0][0]).toBe('A')
  })

  it('renameItem：prompt 期间切主机仍用发起时主机 A 与目录', async () => {
    const { v } = mount(['host', 'remotePath', 'localPath', 'transfers', 'renameItem', 'onDialogOk', 'dialog'])
    v.host.value = 'A'
    v.remotePath.value = '/r'
    const p = v.renameItem('remote', { name: 'old.txt' })
    await flush()
    v.host.value = 'B'
    v.onDialogOk('new.txt')
    await p
    expect(App.SftpRename).toHaveBeenCalledWith('A', '', '/r/old.txt', '/r/new.txt')
  })

  it('uploadPicked：PickLocalFile 期间切主机仍上传到发起时主机 A 与旧目标目录', async () => {
    const { v } = mount(['host', 'remotePath', 'transfers', 'uploadPicked'])
    v.host.value = 'A'
    v.remotePath.value = '/old'
    App.PickLocalFile.mockImplementation(async () => { v.host.value = 'B'; return '/local/f.bin' })
    await v.uploadPicked()
    expect(App.SftpPut).toHaveBeenCalledWith(expect.any(String), 'A', '', '/local/f.bin', '/old/f.bin', false, '')
  })
})

describe('H8 探活/自愈主机守卫', () => {
  it('verifyRemote：探活返回前切主机 ⇒ 不清理/不重连新主机', async () => {
    const { v } = mount(['host', 'connected', 'remoteItems', 'verifyRemote'])
    v.host.value = 'A'
    v.connected.value = true
    v.remoteItems.value = [{ name: 'keep' }]
    let resolveProbe
    App.SftpProbe.mockImplementation(() => new Promise((r) => { resolveProbe = r }))
    const p = v.verifyRemote()
    await Promise.resolve()
    // 探活期间切到 B
    v.host.value = 'B'
    resolveProbe(false) // A 已失效
    await p
    expect(App.SftpDisconnect).not.toHaveBeenCalled()
    expect(App.SftpConnect).not.toHaveBeenCalled()
    expect(v.remoteItems.value).toEqual([{ name: 'keep' }])
  })

  it('recoverConnection：只操作传入 host；当前主机已切走时直接返回', async () => {
    const { v } = mount(['host', 'connected', 'remoteItems', 'remoteSelection', 'recoverConnection'])
    v.host.value = 'B'
    v.connected.value = true
    v.remoteItems.value = [{ name: 'B-item' }]
    await v.recoverConnection('A')
    expect(App.SftpDisconnect).not.toHaveBeenCalled()
    expect(App.SftpConnect).not.toHaveBeenCalled()
    expect(v.connected.value).toBe(true)
    expect(v.remoteItems.value).toEqual([{ name: 'B-item' }])
  })

  it('syncConnection 已连接分支：探活返回前切主机同样不重连', async () => {
    const { v } = mount(['host', 'connected', 'remoteItems', 'syncConnection'])
    v.host.value = 'A'
    v.connected.value = true
    let resolveProbe
    App.SftpProbe.mockImplementation(() => new Promise((r) => { resolveProbe = r }))
    const p = v.syncConnection()
    await Promise.resolve()
    v.host.value = 'B'
    resolveProbe(false)
    await p
    expect(App.SftpDisconnect).not.toHaveBeenCalled()
  })
})

describe('M9 导航失败回滚与切主机/断开复位', () => {
  it('openRemote 失败：remotePath/列表回滚，loading 复位', async () => {
    const { v } = mount(['host', 'remotePath', 'remoteItems', 'remoteLoading', 'openRemote', 'connected'])
    v.host.value = 'A'
    v.remotePath.value = '/old'
    v.remoteItems.value = [{ name: 'keep' }]
    App.SftpList.mockRejectedValueOnce(new Error('denied'))
    await v.openRemote({ name: 'sub', isDir: true })
    expect(v.remotePath.value).toBe('/old')
    expect(v.remoteItems.value).toEqual([{ name: 'keep' }])
    expect(v.remoteLoading.value).toBe(false)
  })

  it('openLocal 失败：localPath/列表回滚', async () => {
    const { v } = mount(['localPath', 'localItems', 'localLoading', 'openLocal'])
    v.localPath.value = '/home/u'
    v.localItems.value = [{ name: 'keep' }]
    App.ListLocal.mockRejectedValueOnce(new Error('denied'))
    await v.openLocal({ name: 'sub', isDir: true })
    expect(v.localPath.value).toBe('/home/u')
    expect(v.localItems.value).toEqual([{ name: 'keep' }])
    expect(v.localLoading.value).toBe(false)
  })

  it('openHit 远程失败：目录不跳转、搜索浮层保持打开', async () => {
    const { v } = mount(['host', 'remotePath', 'remoteItems', 'search', 'openHit'])
    v.host.value = 'A'
    v.remotePath.value = '/root'
    v.search.pane = 'remote'
    v.search.visible = true
    App.SftpList.mockRejectedValueOnce(new Error('boom'))
    await v.openHit({ path: 'sub/a.txt' })
    expect(v.remotePath.value).toBe('/root')
    expect(v.search.visible).toBe(true)
  })

  it('openHit 远程成功：跳到命中目录并选中命中项', async () => {
    const { v } = mount(['host', 'remotePath', 'remoteItems', 'remoteSelection', 'search', 'openHit'])
    v.host.value = 'A'
    v.remotePath.value = '/root'
    v.search.pane = 'remote'
    v.search.visible = true
    App.SftpList.mockResolvedValueOnce([{ name: 'a.txt', isDir: false }])
    await v.openHit({ path: 'sub/a.txt' })
    expect(v.remotePath.value).toBe('/root/sub')
    expect(v.remoteSelection.keys.has('a.txt')).toBe(true)
    expect(v.search.visible).toBe(false)
  })

  it('loadLocal 失败：保留原路径/列表并记错', async () => {
    const { v } = mount(['localPath', 'localItems', 'localLoading', 'loadLocal'])
    v.localPath.value = '/home/u'
    v.localItems.value = [{ name: 'old' }]
    App.ListLocal.mockRejectedValueOnce(new Error('boom'))
    await v.loadLocal()
    expect(v.localPath.value).toBe('/home/u')
    expect(v.localItems.value).toEqual([{ name: 'old' }])
    expect(v.localLoading.value).toBe(false)
  })

  it('loadRemote 失败：保留原路径/列表并复位 loading', async () => {
    const { v } = mount(['host', 'remotePath', 'remoteItems', 'remoteLoading', 'loadRemote'])
    v.host.value = 'A'
    v.remotePath.value = '/r'
    v.remoteItems.value = [{ name: 'old' }]
    App.SftpList.mockRejectedValueOnce(new Error('boom'))
    await v.loadRemote()
    expect(v.remotePath.value).toBe('/r')
    expect(v.remoteItems.value).toEqual([{ name: 'old' }])
    expect(v.remoteLoading.value).toBe(false)
  })

  it('disconnect 作废在途 syncConnection：迟到握手不得把 connected 置回 true', async () => {
    const { v } = mount(['host', 'connected', 'remotePath', 'remoteItems', 'syncConnection', 'disconnect'])
    v.host.value = 'A'
    let resolveConnected
    App.SftpConnected.mockImplementation(() => new Promise((r) => { resolveConnected = r }))
    const p = v.syncConnection()
    await Promise.resolve()
    await v.disconnect()
    resolveConnected(true)
    await p
    expect(v.connected.value).toBe(false)
    expect(App.SftpList).not.toHaveBeenCalled()
  })

  it('onHostChange 复位 loading/selection/pending，并作废旧主机在途响应', async () => {
    const { v } = mount(['host', 'remotePath', 'remoteItems', 'remoteSelection', 'remoteLoading', 'pendingPath', 'pendingHome', 'transfers', 'loadRemote', 'onHostChange'])
    v.host.value = 'A'
    v.remotePath.value = '/r'
    v.remoteItems.value = [{ name: 'A-old' }]
    sel.single(v.remoteSelection, 'A-old')
    v.pendingPath.value = '/old'
    v.pendingHome.value = true
    let resolveList
    App.SftpList.mockImplementationOnce(() => new Promise((r) => { resolveList = r }))
    const p = v.loadRemote()
    await Promise.resolve()
    expect(v.remoteLoading.value).toBe(true)
    const pendingRec = { id: 't1-1', host: 'A', status: '处理中', pending: true }
    v.transfers.value.push(pendingRec)
    v.host.value = 'B'
    v.onHostChange()
    expect(v.remoteLoading.value).toBe(false)
    expect(v.remoteSelection.keys.size).toBe(0)
    expect(v.pendingPath.value).toBe('')
    expect(v.pendingHome.value).toBe(false)
    expect(pendingRec.status).toBe('取消')
    // 旧响应晚到：不得污染新主机视图
    resolveList([{ name: 'A-late' }])
    await p
    expect(v.remoteItems.value).toEqual([])
  })

  it('disconnect 作废在途请求、复位 loading/selection/pending', async () => {
    const { v } = mount(['host', 'remotePath', 'remoteItems', 'remoteSelection', 'remoteLoading', 'connected', 'pendingPath', 'pendingHome', 'loadRemote', 'disconnect'])
    v.host.value = 'A'
    v.remotePath.value = '/r'
    v.connected.value = true
    v.pendingPath.value = '/p'
    v.pendingHome.value = true
    sel.single(v.remoteSelection, 'x')
    let resolveList
    App.SftpList.mockImplementationOnce(() => new Promise((r) => { resolveList = r }))
    const p = v.loadRemote()
    await Promise.resolve()
    await v.disconnect()
    expect(v.connected.value).toBe(false)
    expect(v.remoteLoading.value).toBe(false)
    expect(v.remoteSelection.keys.size).toBe(0)
    expect(v.pendingPath.value).toBe('')
    expect(v.pendingHome.value).toBe(false)
    resolveList([{ name: 'late' }])
    await p
    expect(v.remoteItems.value).toEqual([])
    expect(App.SftpDisconnect).toHaveBeenCalledWith('A')
  })
})

describe('M9 重命名/新建单段名称校验', () => {
  it.each(['', '   ', '.', '..', '../evil', 'a/b', 'a\\b'])('renameItem 拒绝非法名称 %j（不发 SftpRename）', async (bad) => {
    const { v } = mount(['host', 'remotePath', 'renameItem', 'onDialogOk', 'dialog'])
    v.host.value = 'A'
    v.remotePath.value = '/r'
    const p = v.renameItem('remote', { name: 'old.txt' })
    await flush()
    v.onDialogOk(bad)
    await p
    expect(App.SftpRename).not.toHaveBeenCalled()
  })

  it.each(['', '.', '..', 'a/b', 'a\\b'])('mkdirIn 拒绝非法名称 %j（不发 SftpMkdir）', async (bad) => {
    const { v } = mount(['host', 'remotePath', 'mkdirIn', 'onDialogOk', 'dialog'])
    v.host.value = 'A'
    v.remotePath.value = '/r'
    const p = v.mkdirIn('remote')
    await flush()
    v.onDialogOk(bad)
    await p
    expect(App.SftpMkdir).not.toHaveBeenCalled()
  })

  it('合法名称正常创建/重命名', async () => {
    const { v } = mount(['host', 'remotePath', 'mkdirIn', 'renameItem', 'onDialogOk', 'dialog'])
    v.host.value = 'A'
    v.remotePath.value = '/r'
    const p = v.mkdirIn('remote')
    await flush()
    v.onDialogOk('新建文件夹')
    await p
    expect(App.SftpMkdir).toHaveBeenCalledWith('A', '', '/r/新建文件夹')
  })
})

describe('M9 Windows 本地路径与目录覆盖 UI', () => {
  it('onMoveDrop 本地移动：统一走 localpath.join，不硬拼 /', async () => {
    const { v } = mount(['localPath', 'localItems', 'transfers', 'localSelection', 'onMoveDrop'])
    v.localPath.value = 'C:\\work'
    v.localItems.value = [{ name: 'a.txt', isDir: false }]
    v.localSelection.keys = new Set(['a.txt'])
    App.ListLocal.mockResolvedValue([])
    await v.onMoveDrop('local', { item: { name: 'dest', isDir: true }, event: dragEvent('local', ['a.txt']) })
    expect(App.ListLocal).toHaveBeenCalledWith('C:\\work\\dest')
    expect(App.RenameLocal).toHaveBeenCalledWith('C:\\work\\a.txt', 'C:\\work\\dest\\a.txt')
    expect(App.RenameLocal.mock.calls[0][0]).not.toContain('/')
  })

  it('onMoveDrop 纯文件冲突：allowOverwrite=true，保留覆盖选项', async () => {
    const { v } = mount(['localPath', 'localItems', 'conflict', 'onMoveDrop', 'onConflictConfirm'])
    v.localPath.value = '/l'
    v.localItems.value = [{ name: 'a.txt', isDir: false }]
    App.ListLocal.mockResolvedValueOnce([{ name: 'a.txt', isDir: false }])
    const p = v.onMoveDrop('local', { item: { name: 'dest', isDir: true }, event: dragEvent('local', ['a.txt']) })
    await flush()
    expect(v.conflict.visible).toBe(true)
    expect(v.conflict.plan.allowOverwrite).toBe(true)
    v.onConflictConfirm('overwrite')
    await p
    expect(App.RenameLocal).toHaveBeenCalledWith('/l/a.txt', '/l/dest/a.txt')
  })

  it('onMoveDrop 源为目录的冲突：allowOverwrite=false，提示禁用覆盖', async () => {
    const { v } = mount(['localPath', 'localItems', 'conflict', 'onMoveDrop', 'onConflictConfirm'])
    v.localPath.value = '/l'
    v.localItems.value = [{ name: 'dirA', isDir: true }]
    App.ListLocal.mockResolvedValueOnce([{ name: 'dirA', isDir: false }])
    const p = v.onMoveDrop('local', { item: { name: 'dest', isDir: true }, event: dragEvent('local', ['dirA']) })
    await flush()
    expect(v.conflict.visible).toBe(true)
    expect(v.conflict.plan.allowOverwrite).toBe(false)
    expect(v.conflict.plan.conflicts[0].name).toBe('dirA')
    v.onConflictConfirm('skip')
    await p
    expect(App.RenameLocal).not.toHaveBeenCalled()
  })

  it('onMoveDrop 目标已存在目录的冲突：即使源是文件也 allowOverwrite=false', async () => {
    const { v } = mount(['localPath', 'localItems', 'conflict', 'onMoveDrop', 'onConflictConfirm'])
    v.localPath.value = '/l'
    v.localItems.value = [{ name: 'a.txt', isDir: false }]
    App.ListLocal.mockResolvedValueOnce([{ name: 'a.txt', isDir: true }])
    const p = v.onMoveDrop('local', { item: { name: 'dest', isDir: true }, event: dragEvent('local', ['a.txt']) })
    await flush()
    expect(v.conflict.plan.allowOverwrite).toBe(false)
    v.onConflictConfirm('rename')
    await p
    expect(App.RenameLocal).toHaveBeenCalledWith('/l/a.txt', '/l/dest/a (2).txt')
  })

  it('onMoveDrop 远程：目标目录列表加载期间切主机则中止，不发 SftpMove', async () => {
    const { v } = mount(['host', 'remotePath', 'remoteItems', 'transfers', 'onHostChange', 'onMoveDrop'])
    v.host.value = 'A'
    v.remotePath.value = '/r'
    v.remoteItems.value = [{ name: 'a.txt', isDir: false }]
    App.SftpList.mockImplementationOnce(async () => { v.host.value = 'B'; v.onHostChange(); return [] })
    await v.onMoveDrop('remote', { item: { name: 'dest', isDir: true }, event: dragEvent('remote', ['a.txt']) })
    expect(App.SftpMove).not.toHaveBeenCalled()
  })

  it('runBatch 本地下载目标目录走 localpath.join（Windows 反斜杠）', async () => {
    const { v } = mount(['host', 'remotePath', 'localPath', 'localItems', 'remoteItems', 'transfers', 'runBatch'])
    v.host.value = 'A'
    v.remotePath.value = '/r'
    v.localPath.value = 'C:\\dl'
    App.SftpGet.mockResolvedValue(undefined)
    await v.runBatch({
      direction: 'download', names: ['a.txt'], sourceDir: '/r', targetDir: 'C:\\dl',
      sourceItems: [{ name: 'a.txt', isDir: false }], gesture: 'single', existingNames: [],
    })
    expect(App.SftpGet).toHaveBeenCalledWith(expect.any(String), 'A', '', '/r/a.txt', 'C:\\dl\\a.txt', false, '')
  })

  it('runBatch 本地上传源目录走 localpath.join（Windows 反斜杠）', async () => {
    const { v } = mount(['host', 'remotePath', 'localPath', 'localItems', 'remoteItems', 'transfers', 'runBatch'])
    v.host.value = 'A'
    v.remotePath.value = '/r'
    v.localPath.value = 'C:\\work'
    App.SftpPut.mockResolvedValue(undefined)
    await v.runBatch({
      direction: 'upload', names: ['a.txt'], sourceDir: 'C:\\work', targetDir: '/r',
      sourceItems: [{ name: 'a.txt', isDir: false }], gesture: 'single', existingNames: [],
    })
    expect(App.SftpPut).toHaveBeenCalledWith(expect.any(String), 'A', '', 'C:\\work\\a.txt', '/r/a.txt', false, '')
  })

  it('runBatch 另存副本：清选中用 sourceName 摘掉原选中项，并保留新副本名', async () => {
    const { v } = mount(['host', 'remotePath', 'localPath', 'localItems', 'remoteItems', 'remoteSelection', 'transfers', 'runBatch', 'conflict', 'onConflictConfirm'])
    v.host.value = 'A'
    v.remotePath.value = '/r'
    v.localPath.value = '/l'
    v.localItems.value = [{ name: 'a.txt', isDir: false }]
    sel.single(v.remoteSelection, 'a.txt')
    App.SftpGet.mockResolvedValue(undefined)
    const p = v.runBatch({
      direction: 'download', names: ['a.txt'], sourceDir: '/r', targetDir: '/l',
      sourceItems: [{ name: 'a.txt', isDir: false }], hiddenSelected: 0,
    })
    await flush()
    expect(v.conflict.visible).toBe(true)
    v.onConflictConfirm('rename')
    await p
    const rec = v.transfers.value.at(-1)
    expect(rec.name).toBe('a (2).txt')
    expect(rec.sourceName).toBe('a.txt')
    expect(App.SftpGet.mock.calls.at(-1)[4]).toBe('/l/a (2).txt')
    expect(v.remoteSelection.keys.has('a.txt')).toBe(false)
  })
})

describe('书签并发双去重', () => {
  it('同一书签并发点击只发一次 AddBookmark，内存列表只有一条', async () => {
    const { v } = mount(['host', 'remotePath', 'toggleBookmark'])
    v.host.value = 'A'
    v.remotePath.value = '/data'
    let release
    App.AddBookmark.mockImplementationOnce(() => new Promise((r) => { release = r }))
    const p1 = v.toggleBookmark('remote')
    const p2 = v.toggleBookmark('remote')
    await flush()
    release()
    await Promise.all([p1, p2])
    const loc = useLocationsStore()
    expect(App.AddBookmark).toHaveBeenCalledTimes(1)
    expect(loc.bookmarks.filter((b) => b.path === '/data')).toHaveLength(1)
  })
})

describe('目录覆盖 UI 模板接线', () => {
  it('SftpView 将 conflict.plan.allowOverwrite 传给 ConflictDialog', () => {
    const src = readFileSync(new URL('./SftpView.vue', import.meta.url), 'utf8')
    expect(src).toContain(':allow-overwrite="conflict.plan ? conflict.plan.allowOverwrite !== false : true"')
    // onMoveDrop 根据源/目标是否目录计算 allowOverwrite
    const fn = src.slice(src.indexOf('async function onMoveDrop'))
    expect(fn).toContain('hasDirConflict')
    expect(fn).toContain('allowOverwrite: !hasDirConflict')
  })
})

describe('M9 模态框键盘隔离与 Promise 不被覆盖', () => {
  it('打开第二个确认框时旧 Promise 以 null 结算，不会永久悬挂', async () => {
    const { v } = mount(['openConfirm', 'onDialogOk', 'dialog'])
    const p1 = v.openConfirm('旧', 'old')
    const p2 = v.openConfirm('新', 'new')
    await expect(p1).resolves.toBe(null)
    v.onDialogOk(true)
    await expect(p2).resolves.toBe(true)
    expect(v.dialog.value.visible).toBe(false)
  })

  it('模态框可见时 onKeydown(Delete) 被隔离：不弹出删除确认覆盖当前 dialogResolve', async () => {
    const { v } = mount(['remoteSelection', 'dialog', 'openConfirm', 'onDialogOk', 'onKeydown', 'host'])
    v.host.value = 'A'
    sel.single(v.remoteSelection, 'x')
    const pending = v.openConfirm('当前对话框', 'msg')
    const ev = { key: 'Delete', target: { tagName: 'LI', isContentEditable: false, closest: () => null }, preventDefault: vi.fn() }
    v.onKeydown(ev)
    expect(v.dialog.value.title).toBe('当前对话框')
    expect(ev.preventDefault).not.toHaveBeenCalled()
    v.onDialogOk(true)
    await pending
  })
})
