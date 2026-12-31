import { ref, computed } from 'vue'
import { copyPayload } from '../utils/copy'
import { join as localJoin, validateEntryName } from '../utils/localpath'
import { posixJoin } from '../utils/remotepath'
import { nextTransferSeq, transferID } from '../utils/batch'
import { applyOutcome, pushTransfer } from '../utils/queue'

/**
 * File CRUD and clipboard actions shared across SFTP local/remote panes.
 */
export function useSftpOperations({
  host,
  connected,
  localPath,
  remotePath,
  visibleRemoteItems,
  menu,
  transfers,
  itemsFor,
  visibleFor,
  selectionFor,
  hiddenSelectedCount,
  openConfirm,
  openPrompt,
  closeMenu,
  loadLocal,
  loadRemote,
  runBatch,
  dispatchTransfer,
  remoteOpFailed,
  sel,
  err,
  info,
  bindings,
}) {
  const {
    CopyFilesToClipboard, ClipboardTempDir, DeleteLocal, SftpRemoveRecursive,
    RenameLocal, SftpRename, MkdirLocal, SftpMkdir, PickLocalFile, StatLocal,
  } = bindings

  const clipboardFileSupport = ref(false)

  const COPY_ITEMS = computed(() => {
    const items = [
      { key: 'copy-name', label: '文件名' },
      { key: 'copy-path', label: '全路径' },
    ]
    if (clipboardFileSupport.value) {
      items.push({ key: 'copy-file', label: '文件', disabled: menu.value.pane === 'remote' && !connected.value })
    }
    return items
  })

  async function copyText(pane, names, kind) {
    if (!names.length) return
    const text = copyPayload(kind, names, { pane, localPath: localPath.value, remotePath: remotePath.value })
    try {
      await navigator.clipboard.writeText(text)
      info('已复制 ' + names.length + ' 个' + (kind === 'copy-name' ? '文件名' : '全路径') + '到剪贴板')
    } catch (e) { err(e) }
  }

  async function copyFilesAsObjects(pane, names) {
    if (!names.length) return
    try {
      if (pane === 'local') {
        const paths = names.map((n) => localJoin(localPath.value || '/', n))
        await CopyFilesToClipboard(paths)
        info('已复制 ' + paths.length + ' 个文件到剪贴板（可直接粘贴到文件管理器）')
        return
      }
      const tmp = await ClipboardTempDir()
      const s = await runBatch({
        direction: 'download',
        names,
        sourceDir: remotePath.value,
        targetDir: tmp,
        sourceItems: visibleRemoteItems.value,
        gesture: 'batch',
        hiddenSelected: 0,
        keepSelection: true,
        existingNames: [],
      })
      if (!s) { await err('复制已取消，未写入剪贴板'); return }
      if (s.cancelled) { await err('复制已取消，未写入剪贴板'); return }
      const paths = s.results.filter((r) => r.status === '完成').map((r) => localJoin(tmp, r.name))
      if (!paths.length) { await err('复制失败：没有成功的项（见传输队列）'); return }
      await CopyFilesToClipboard(paths)
      info('已复制 ' + paths.length + ' 个文件到剪贴板（可直接粘贴到文件管理器）')
      if (s.failed > 0) await err('有 ' + s.failed + ' 项复制失败（见传输队列）')
    } catch (e) {
      err(e)
    }
  }

  async function removeSelected(pane) {
    const h = host.value
    const base = pane === 'local' ? (localPath.value || '/') : remotePath.value
    const s = selectionFor(pane)
    const names = [...s.keys]
    if (!names.length) return
    const items = itemsFor(pane)
    const hidden = hiddenSelectedCount(s, visibleFor(pane))
    const hasDir = (items || []).some((it) => s.keys.has(it.name) && it.isDir)
    const msg = '删除' + (pane === 'local' ? '本地' : '远程') + ' ' + names.length + ' 项？' +
      (hasDir ? '（含目录，将递归删除）' : '') + (hidden ? '（其中 ' + hidden + ' 项被过滤隐藏）' : '')
    const ok = await openConfirm('确认删除', msg)
    if (!ok) return
    if (pane === 'remote' && host.value !== h) { await err('已切换主机，取消本次远程删除'); return }
    const removed = []
    for (const n of names) {
      if (pane === 'remote' && host.value !== h) break
      const full = pane === 'local' ? localJoin(base, n) : posixJoin(base, n)
      const rec = { direction: pane === 'local' ? 'move' : 'download', name: n, src: full, dst: '', size: 0, status: '处理中', startedAt: Date.now() }
      pushTransfer(transfers.value, rec)
      try {
        if (pane === 'local') await DeleteLocal(full)
        else await SftpRemoveRecursive(h, '', full)
        rec.status = '完成'
        removed.push(n)
      } catch (e) {
        rec.status = '失败'
        rec.reason = String((e && e.message) || e)
        if (pane === 'local') err(e)
        else await remoteOpFailed(e, h)
      }
      rec.elapsed = Math.floor((Date.now() - rec.startedAt) / 1000)
    }
    if (pane === 'local') await loadLocal()
    else if (host.value === h) await loadRemote()
    if (pane === 'local' || host.value === h) sel.remove(s, removed)
  }

  async function renameItem(pane, it) {
    if (!it || it.name === '..') { closeMenu(); return }
    const h = host.value
    const base = pane === 'local' ? (localPath.value || '/') : remotePath.value
    const newName = await openPrompt('重命名', '新名称：', it.name)
    if (!newName || newName === it.name) { closeMenu(); return }
    const invalid = validateEntryName(newName)
    if (invalid) { await err('重命名失败：' + invalid); closeMenu(); return }
    try {
      if (pane === 'local') {
        await RenameLocal(localJoin(base, it.name), localJoin(base, newName))
        await loadLocal()
      } else {
        await SftpRename(h, '', posixJoin(base, it.name), posixJoin(base, newName))
        if (host.value === h) await loadRemote()
      }
    } catch (e) {
      if (pane === 'local') err(e)
      else await remoteOpFailed(e, h)
    }
    closeMenu()
  }

  async function mkdirIn(pane) {
    const h = host.value
    const base = pane === 'local' ? (localPath.value || '/') : remotePath.value
    const name = await openPrompt('新建文件夹', '新建文件夹名称：', '')
    if (!name) return
    const invalid = validateEntryName(name)
    if (invalid) { await err('新建文件夹失败：' + invalid); return }
    try {
      if (pane === 'local') {
        await MkdirLocal(localJoin(base, name))
        await loadLocal()
      } else {
        await SftpMkdir(h, '', posixJoin(base, name))
        if (host.value === h) await loadRemote()
      }
    } catch (e) {
      if (pane === 'local') err(e)
      else await remoteOpFailed(e, h)
    }
  }

  async function uploadPicked() {
    let t = null
    const h = host.value
    const base = remotePath.value
    try {
      const local = await PickLocalFile()
      if (!local) return
      const name = local.split(/[\\/]/).pop()
      t = { id: transferID(nextTransferSeq(), 0), direction: 'upload', name, src: local, dst: posixJoin(base, name), size: 0, status: '处理中', startedAt: Date.now(), partPath: '', resume: false, isDir: false, host: h }
      try { t.size = await StatLocal(local) } catch { t.size = 0 }
      pushTransfer(transfers.value, t)
      await dispatchTransfer(t)
      if (host.value === h) await loadRemote()
    } catch (e) {
      await remoteOpFailed(e, h)
      if (t) {
        applyOutcome(t, { ok: false, error: e })
        t.elapsed = Math.floor((Date.now() - t.startedAt) / 1000)
      }
    }
  }

  return {
    clipboardFileSupport,
    COPY_ITEMS,
    copyText,
    copyFilesAsObjects,
    removeSelected,
    renameItem,
    mkdirIn,
    uploadPicked,
  }
}
