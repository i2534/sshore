// 「复制 → 文件」的行为测试（迁移自原源码正则接线测试）：
// 直接执行 useSftpOperations().copyFilesAsObjects 验证本地直写、远程临时目录下载、
// 取消不写剪贴板、只写完成项、部分失败记录 error 等核心契约。
import { describe, it, expect, vi } from 'vitest'
import { ref } from 'vue'
import { useSftpOperations } from '../composables/useSftpOperations'
import * as sel from '../utils/selection'

function makeOpsHarness(overrides = {}) {
  const host = ref(overrides.host ?? 'h1')
  const connected = ref(overrides.connected ?? true)
  const localPath = ref(overrides.localPath ?? '/local')
  const remotePath = ref(overrides.remotePath ?? '/remote')
  const visibleRemoteItems = ref(overrides.visibleRemoteItems ?? [{ name: 'a.txt', isDir: false }])
  const menu = ref({ visible: true, pane: overrides.pane ?? 'remote', item: null })
  const transfers = ref([])
  const err = vi.fn(async () => {})
  const info = vi.fn(async () => {})
  const runBatch = overrides.runBatch ?? vi.fn(async () => ({ ok: 1, skipped: 0, failed: 0, cancelled: false, results: [{ name: 'a.txt', status: '完成' }] }))
  const bindings = {
    CopyFilesToClipboard: vi.fn(async () => {}),
    ClipboardTempDir: vi.fn(async () => '/tmp/sshore-clip'),
    DeleteLocal: vi.fn(async () => {}),
    SftpRemoveRecursive: vi.fn(async () => {}),
    RenameLocal: vi.fn(async () => {}),
    SftpRename: vi.fn(async () => {}),
    MkdirLocal: vi.fn(async () => {}),
    SftpMkdir: vi.fn(async () => {}),
    PickLocalFile: vi.fn(async () => ''),
    StatLocal: vi.fn(async () => 0),
    ...overrides.bindings,
  }
  const ops = useSftpOperations({
    host, connected, localPath, remotePath, visibleRemoteItems, menu, transfers,
    itemsFor: () => [], visibleFor: () => [], selectionFor: () => sel.createSelection(),
    hiddenSelectedCount: () => 0,
    openConfirm: vi.fn(async () => true),
    openPrompt: vi.fn(async () => ''),
    closeMenu: vi.fn(),
    loadLocal: vi.fn(async () => {}),
    loadRemote: vi.fn(async () => {}),
    runBatch,
    dispatchTransfer: vi.fn(async () => {}),
    remoteOpFailed: vi.fn(async () => {}),
    sel, err, info, bindings,
  })
  return { ops, err, info, runBatch, bindings, menu, connected }
}

describe('useSftpOperations 复制「文件」行为测试', () => {
  it('本地面板直接拼绝对路径写入剪贴板', async () => {
    const h = makeOpsHarness({ localPath: '/docs' })
    await h.ops.copyFilesAsObjects('local', ['a.txt', 'b.txt'])
    expect(h.bindings.CopyFilesToClipboard).toHaveBeenCalledWith(['/docs/a.txt', '/docs/b.txt'])
    expect(h.info).toHaveBeenCalledWith(expect.stringContaining('可直接粘贴到文件管理器'))
  })

  it('远程面板先建临时目录再调用 runBatch（空目标、不改选中集），仅写入完成项', async () => {
    const runBatch = vi.fn(async () => ({
      ok: 1, skipped: 0, failed: 1, cancelled: false,
      results: [{ name: 'ok.txt', status: '完成' }, { name: 'bad.txt', status: '失败' }],
    }))
    const h = makeOpsHarness({ runBatch })
    await h.ops.copyFilesAsObjects('remote', ['ok.txt', 'bad.txt'])
    expect(runBatch).toHaveBeenCalledWith(expect.objectContaining({
      direction: 'download',
      targetDir: '/tmp/sshore-clip',
      existingNames: [],
      hiddenSelected: 0,
      keepSelection: true,
    }))
    expect(h.bindings.CopyFilesToClipboard).toHaveBeenCalledWith(['/tmp/sshore-clip/ok.txt'])
    expect(h.err).toHaveBeenCalledWith(expect.stringContaining('1 项复制失败'))
  })

  it('中途取消或冲突框返回 null 时绝不写剪贴板', async () => {
    const hNull = makeOpsHarness({ runBatch: vi.fn(async () => null) })
    await hNull.ops.copyFilesAsObjects('remote', ['a.txt'])
    expect(hNull.bindings.CopyFilesToClipboard).not.toHaveBeenCalled()
    expect(hNull.err).toHaveBeenCalledWith('复制已取消，未写入剪贴板')

    const hCancel = makeOpsHarness({
      runBatch: vi.fn(async () => ({ ok: 1, failed: 0, cancelled: true, results: [{ name: 'a.txt', status: '完成' }] })),
    })
    await hCancel.ops.copyFilesAsObjects('remote', ['a.txt'])
    expect(hCancel.bindings.CopyFilesToClipboard).not.toHaveBeenCalled()
    expect(hCancel.err).toHaveBeenCalledWith('复制已取消，未写入剪贴板')
  })

  it('COPY_ITEMS 在 Linux（clipboardFileSupport=false）时不渲染「文件」，未连接远程时置灰', () => {
    const h = makeOpsHarness({ pane: 'remote', connected: false })
    expect(h.ops.COPY_ITEMS.value.map((i) => i.key)).toEqual(['copy-name', 'copy-path'])
    h.ops.clipboardFileSupport.value = true
    expect(h.ops.COPY_ITEMS.value).toEqual([
      { key: 'copy-name', label: '文件名' },
      { key: 'copy-path', label: '全路径' },
      { key: 'copy-file', label: '文件', disabled: true },
    ])
  })

  it('零成功项时写 error 且不写剪贴板', async () => {
    const h = makeOpsHarness({
      runBatch: vi.fn(async () => ({ ok: 0, failed: 1, cancelled: false, results: [{ name: 'a.txt', status: '失败' }] })),
    })
    await h.ops.copyFilesAsObjects('remote', ['a.txt'])
    expect(h.bindings.CopyFilesToClipboard).not.toHaveBeenCalled()
    expect(h.err).toHaveBeenCalledWith(expect.stringContaining('复制失败：没有成功的项'))
  })
})
