import { ref, reactive, computed, watch } from 'vue'
import { join as localJoin } from '../utils/localpath'
import { posixJoin } from '../utils/remotepath'
import { planTasks, classify, applyPolicy, needsConfirm, summarize, nextTransferSeq, transferID } from '../utils/batch'
import {
  failureText, applyProgress, applyOutcome, applyCancelResult, applyBatchCancel,
  shouldDispatch, hasCancelled, pushTransfer, cancelPendingBatch,
} from '../utils/queue'
import { BOTTOM_TAB_DEBOUNCE_MS, shouldReplacePending, isTransferSummaryLog } from '../utils/bottomtab'

/**
 * Transfer queue, bottom-tab auto-switch, live elapsed clock, conflict dialog,
 * and sequential batch transfer orchestration.
 */
export function useSftpTransfers({
  host,
  connected,
  localSelection,
  remoteSelection,
  visibleLocalItems,
  visibleRemoteItems,
  visibleFor,
  hiddenSelectedCount,
  loadLocal,
  loadRemote,
  remoteOpFailed,
  logStore,
  sel,
  err,
  bindings,
}) {
  const {
    SftpGet, SftpGetDir, SftpPut, SftpPutRecursive,
    SftpTransferCancel, DeleteLocal, SftpRemove,
  } = bindings

  const transfers = ref([])
  const now = ref(Date.now())
  let clockTimer = null

  const conflict = reactive({ visible: false, resolve: null, plan: null, hiddenSelected: 0 })

  const bottomTab = ref('transfer')
  let bottomTabTimer = null
  let pendingBottomTab = null

  function requestBottomTab(tab) {
    const incoming = { tab }
    if (!shouldReplacePending(pendingBottomTab, incoming)) return
    pendingBottomTab = incoming
    if (bottomTabTimer !== null) clearTimeout(bottomTabTimer)
    bottomTabTimer = setTimeout(() => {
      bottomTabTimer = null
      if (pendingBottomTab) {
        bottomTab.value = pendingBottomTab.tab
        pendingBottomTab = null
      }
    }, BOTTOM_TAB_DEBOUNCE_MS)
  }

  function selectBottomTab(tab) {
    if (bottomTabTimer !== null) { clearTimeout(bottomTabTimer); bottomTabTimer = null }
    pendingBottomTab = null
    bottomTab.value = tab
  }

  function cancelPendingBottomTab() {
    if (bottomTabTimer !== null) { clearTimeout(bottomTabTimer); bottomTabTimer = null }
    pendingBottomTab = null
  }

  const runningTransferCount = computed(() => transfers.value.filter((t) => t.status === '处理中').length)
  const failedTransferCount = computed(() => transfers.value.filter((t) => t.status === '失败').length)

  watch(() => transfers.value.length, () => requestBottomTab('transfer'))
  watch(() => logStore.seq, () => {
    if (runningTransferCount.value) return
    const last = logStore.logs[logStore.logs.length - 1]
    if (last && isTransferSummaryLog(last.message)) return
    requestBottomTab('log')
  })

  function startClock() {
    if (!clockTimer) clockTimer = setInterval(() => { now.value = Date.now() }, 1000)
  }

  function stopClock() {
    if (clockTimer) { clearInterval(clockTimer); clockTimer = null }
  }

  function onTransferProgress(frame) {
    applyProgress(transfers.value, frame)
    requestBottomTab('transfer')
  }

  function askConflict(plan, hiddenSelected) {
    if (conflict.resolve) { const prev = conflict.resolve; conflict.resolve = null; prev(null) }
    return new Promise((resolve) => {
      conflict.visible = true
      conflict.resolve = resolve
      conflict.plan = plan
      conflict.hiddenSelected = hiddenSelected
    })
  }

  function onConflictConfirm(policy) {
    conflict.visible = false
    const resolve = conflict.resolve
    conflict.resolve = null
    if (resolve) resolve(policy)
  }

  function onConflictCancel() {
    conflict.visible = false
    const resolve = conflict.resolve
    conflict.resolve = null
    if (resolve) resolve(null)
  }

  async function dispatchTransfer(rec) {
    rec.status = '处理中'
    rec.reason = ''
    rec.elapsed = 0
    rec.cancelRequested = false
    rec.cancelFailed = false
    rec.pendingCancel = false
    rec.cancelOk = false
    rec.outcome = null
    rec.pending = false
    rec.hasProgress = false
    rec.done = undefined
    rec.total = undefined
    rec.filesDone = undefined
    rec.filesTotal = undefined
    rec.phase = ''
    const h = rec.host || host.value
    if (!rec.host) rec.host = h
    rec.startedAt = Date.now()
    let endedAt = 0
    try {
      if (rec.direction === 'download') {
        await (rec.isDir ? SftpGetDir(rec.id, h, '', rec.src, rec.dst, rec.resume, rec.partPath) : SftpGet(rec.id, h, '', rec.src, rec.dst, rec.resume, rec.partPath))
      } else {
        await (rec.isDir ? SftpPutRecursive(rec.id, h, '', rec.src, rec.dst, rec.resume, rec.partPath) : SftpPut(rec.id, h, '', rec.src, rec.dst, rec.resume, rec.partPath))
      }
      applyOutcome(rec, { ok: true })
      if (host.value === h && !connected.value) connected.value = true
    } catch (e) {
      endedAt = Date.now()
      applyOutcome(rec, { ok: false, error: e })
      if (rec.cancelRequested) err(e)
      else await remoteOpFailed(e, h)
    }
    rec.elapsed = Math.floor(((endedAt || Date.now()) - rec.startedAt) / 1000)
    return rec.status
  }

  async function cancelTransfer(rec) {
    if (!rec || !rec.id) return
    const plan = applyBatchCancel(transfers.value, rec)
    if (!plan.inFlight) return
    try {
      applyCancelResult(rec, await SftpTransferCancel(rec.id))
    } catch (e) {
      applyCancelResult(rec, false)
      err(e)
    }
  }

  async function retryItem(rec) {
    if (!rec || !rec.id) return
    const h = rec.host || host.value
    const keep = rec.partPath
    rec.resume = false
    rec.partPath = keep
    await dispatchTransfer(rec)
    if (rec.direction === 'download') await loadLocal()
    else if (host.value === h) await loadRemote()
  }

  async function resumeItem(rec) {
    if (!rec || !rec.id || !rec.partPath || rec.isDir) return
    const h = rec.host || host.value
    rec.resume = true
    await dispatchTransfer(rec)
    if (rec.direction === 'download') await loadLocal()
    else if (host.value === h) await loadRemote()
  }

  async function cleanItem(rec) {
    if (!rec || !rec.partPath || rec.cleaning) return
    rec.cleaning = true
    const h = rec.host || host.value
    try {
      if (rec.direction === 'download') await DeleteLocal(rec.partPath)
      else await SftpRemove(h, '', rec.partPath)
      rec.partPath = ''
      logStore.add({ source_id: 'sftp', source_type: 'sftp', level: 'info', ts: new Date().toISOString(), message: '已清理临时文件 ' + rec.src })
    } catch (e) {
      if (rec.direction === 'download') err('清理临时文件失败：' + String((e && e.message) || e))
      else await remoteOpFailed(e, h)
    } finally {
      rec.cleaning = false
    }
  }

  async function runBatch({ direction, names, sourceDir, targetDir, sourceItems, systemPaths, gesture = 'batch', hiddenSelected, keepSelection = false, existingNames }) {
    const batchHost = host.value
    const sourceSelection = direction === 'upload' ? localSelection : remoteSelection
    const targetItems = direction === 'download' ? visibleLocalItems.value : visibleRemoteItems.value
    const tasks = systemPaths
      ? systemPaths.map((i) => ({ name: i.name, src: i.path, dst: (direction === 'download' ? localJoin : posixJoin)(targetDir, i.name), isDir: i.isDir }))
      : planTasks({
        direction, names, sourceDir, targetDir,
        isDirMap: (sourceItems || []).reduce((m, it) => (m[it.name] = it.isDir, m), {}),
        joinSource: direction === 'upload' ? localJoin : posixJoin,
        joinTarget: direction === 'upload' ? posixJoin : localJoin,
      })
    const hidden = hiddenSelected ?? hiddenSelectedCount(sourceSelection, visibleFor(direction === 'upload' ? 'local' : 'remote'))
    const existing = existingNames ?? (targetItems || []).map((it) => it.name)
    const { clean, conflicts } = classify(tasks, existing)
    let run = clean
    let skipped = []
    if (gesture === 'single') {
      run = clean.concat(conflicts)
    } else if (needsConfirm({ conflictCount: conflicts.length, hiddenSelected: hidden })) {
      const policy = await askConflict({ conflicts, total: tasks.length, target: targetDir, hiddenSelected: hidden }, hidden)
      if (policy === null) return null
      const applied = applyPolicy(conflicts, policy, existing)
      skipped = applied.skipped
      run = clean.concat(applied.run)
    }
    const results = skipped.map((t) => ({ ...t, status: '跳过' }))
    for (const t of skipped) pushTransfer(transfers.value, { direction, name: t.name, src: t.src, dst: t.dst, size: 0, status: '跳过', elapsed: 0 })
    const seq = nextTransferSeq()
    const batch = run.map((t, n) => ({
      id: transferID(seq, n), direction, name: t.name, sourceName: t.sourceName || t.name, src: t.src, dst: t.dst,
      size: 0, status: '处理中', startedAt: 0, partPath: '', resume: false, isDir: !!t.isDir, pending: true,
      host: batchHost,
    }))
    for (const rec of batch) pushTransfer(transfers.value, rec)
    for (const rec of batch) {
      if (!shouldDispatch(rec)) break
      if (host.value !== batchHost) {
        cancelPendingBatch(batch)
        break
      }
      rec.pending = false
      rec.pendingCancel = false
      await dispatchTransfer(rec)
      results.push(rec)
    }
    if (direction === 'download') await loadLocal()
    else if (host.value === batchHost) await loadRemote()
    const s = summarize(results)
    logStore.add({
      source_id: 'sftp', source_type: 'sftp', level: s.failed ? 'error' : 'info', ts: new Date().toISOString(),
      message: '批量' + direction + ' ' + results.length + ' 项：成功 ' + s.ok + ' 跳过 ' + s.skipped + ' 失败 ' + s.failed,
    })
    const doneNames = results.filter((r) => r.status === '完成').map((r) => r.sourceName || r.name)
    if (!keepSelection) sel.remove(sourceSelection, doneNames)
    return { ...s, results, cancelled: hasCancelled(batch) }
  }

  async function copyFailures() {
    const failed = transfers.value.filter((t) => t.status === '失败')
    if (!failed.length) return
    const text = failed.map((t) => failureText(t)).join('\n')
    try { await navigator.clipboard.writeText(text) } catch (e) { err(e) }
  }

  return {
    transfers,
    now,
    conflict,
    bottomTab,
    runningTransferCount,
    failedTransferCount,
    requestBottomTab,
    selectBottomTab,
    cancelPendingBottomTab,
    startClock,
    stopClock,
    onTransferProgress,
    askConflict,
    onConflictConfirm,
    onConflictCancel,
    dispatchTransfer,
    cancelTransfer,
    retryItem,
    resumeItem,
    cleanItem,
    runBatch,
    copyFailures,
  }
}
