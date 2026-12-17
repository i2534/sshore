// 传输队列状态映射：纯函数，供 TransferQueue.vue 与批量编排复用。
// 状态取值来自后端/编排写入的中文文案：'处理中' | '完成' | '跳过' | '失败' | '取消'。
//
// Task 14 修复轮 1（评审 I1/I3/I4/M1）：终态、取消结果、进度/进度条的**决策全部在本文件**，
// SftpView.vue 与 TransferQueue.vue 只调用这里导出的纯函数。单测打的因此就是生产路径，
// 不再是「组件里内联一套、测试里断言另一套」。
export function statusClass(status) {
  if (status === '完成') return 'done'
  if (status === '失败') return 'err'
  if (status === '取消') return 'cancel'
  if (status === '跳过') return 'skip'
  return 'doing'
}

export function summarizeQueue(transfers) {
  const out = { ok: 0, skipped: 0, failed: 0, cancelled: 0, running: 0, total: transfers.length }
  for (const t of transfers) {
    if (t.status === '完成') out.ok++
    else if (t.status === '跳过') out.skipped++
    else if (t.status === '失败') out.failed++
    else if (t.status === '取消') out.cancelled++
    else out.running++
  }
  return out
}

// 队列行的展示状态：未派发的排队项（pending=true，内部状态仍是「处理中」以便取消/汇总逻辑
// 保持一致）显示为「排队中」，不再谎称已经在传输。
export function displayStatus(t) {
  if (t && t.status === RUNNING_TEXT && t.pending) return '排队中'
  return t && t.status ? t.status : ''
}

// 运行中耗时：排队未派发项从派发时刻（startedAt 由 dispatchTransfer 在真正开始时写入）起算，
// 排队期间恒为 0，避免把排队等待时间混进传输耗时。
export function elapsedOf(t, now) {
  if (!t) return 0
  if (t.status === RUNNING_TEXT) {
    if (t.pending) return 0
    const started = Number(t.startedAt || 0)
    if (!(started > 0)) return 0
    return Math.max(0, Math.floor((Number(now) - started) / 1000))
  }
  return Number(t.elapsed) || 0
}

export function directionArrow(direction) {
  if (direction === 'download') return '⬇'
  if (direction === 'upload') return '⬆'
  if (direction === 'copy') return '📋'
  if (direction === 'move') return '➡'
  return '•'
}

export function failureText(transfer) {
  return `${transfer.src || transfer.name} → ${transfer.dst || ''}：${transfer.reason || '未知原因'}`
}

// —— Task 14：传输进度/取消/重试/续传的渲染决策（纯函数）——

// 渲染文案常量：**唯一来源**。组件与用例都从这里取值，改文案必须在用例里一起改。
export const DONE_TEXT = '完成'
export const FAILED_TEXT = '失败'
export const CANCELLED_TEXT = '取消'
export const SKIPPED_TEXT = '跳过'
export const RUNNING_TEXT = '处理中'
// 提交已完成的窄窗口里取消可以如实返回 true，但传输方法最终返回 nil：必须渲染成
// 「取消过晚（已完成）」并保留目标文件，绝不改写为取消（Task 10 评审）。
export const CANCELLED_LATE_TEXT = '取消过晚（已完成）'
export const CANCELLING_TEXT = '取消中…'
// Cancel 明确返回 false（已提交/未知/从未开始/batch 后端恒 false）：诚实告知没取消到，
// 绝不停在「取消中…」的假象里（评审 I3）。
export const CANCEL_FAILED_TEXT = '未能取消'
export const WAITING_FRAME_TEXT = '等待进度上报…'
export const SCANNING_TEXT = '准备中…'
export const UNKNOWN_PROGRESS_TEXT = '未知进度'

// 传输队列上限：只增不减会让长会话 DOM/内存无限增长。优先回收最旧的终态项；
// 仍在进行/排队的项不丢弃（宁可暂时超限，也不隐藏用户正在等待的任务）。
export const TRANSFER_QUEUE_CAP = 200
const TERMINAL_STATUSES = new Set([DONE_TEXT, FAILED_TEXT, CANCELLED_TEXT, SKIPPED_TEXT])

export function pushTransfer(list, rec, cap = TRANSFER_QUEUE_CAP) {
  if (!Array.isArray(list) || !rec) return list
  list.push(rec)
  while (list.length > cap) {
    const idx = list.findIndex((t) => t && TERMINAL_STATUSES.has(t.status))
    if (idx < 0) break
    list.splice(idx, 1)
  }
  return list
}

// 临时文件中缀：必须与 Go 侧 sftp.PartMarker（internal/sftp/partname.go:12）逐字一致。
// 命名规则：<name>.sshore-sftppart-…（常规）或 .sshore-sftppart-…（退化短名），
// 备份名复用同一中缀，因此中缀判定一条覆盖全部（watch/scan.go 已改用 sftp.PartMarker）。
// 互钉是**双向**的：queue.test.js 读 partname.go 的常量比对，partname_test.go 读本文件的
// PART_MARKER 比对 —— 只改一侧（哪怕连自己那侧的字面量用例一起改）也会在另一侧变红（M2）。
export const PART_MARKER = '.sshore-sftppart-'

// 进度事件名**只在这里出现一次**：Go 侧 app.go 的事件名改名而这里没改，
// 订阅会静默失效（不报错、只是永远没有进度），所以 queue.test.js 钉死字面量。
export const TRANSFER_PROGRESS_EVENT = 'sftp:transfer-progress'

export function isInternalTempName(name) {
  return String(name || '').includes(PART_MARKER)
}

// percentOf：total<0（未知/降级扫描）返回 null ⇒ 不定进度条；
// total==0 视为 100%（0 字节文件完成即 100%，spec §8）；其余 clamp 到 0..100（乱序帧回退钳 0）。
export function percentOf(t) {
  const total = Number(t && t.total)
  const done = Number((t && t.done) || 0)
  // 只接受数字：缺失/字符串一律 null（Number(null)===0 会被误当成 0 字节文件 → 假 100%）。
  if (typeof (t && t.total) !== 'number' || !Number.isFinite(total) || total < 0) return null
  if (total === 0) return 100
  return Math.max(0, Math.min(100, (done / total) * 100))
}

// speedOf：以队列项的 startedAt（本地时钟）为起点算平均速度；时间差<=0 时返回 0，
// 绝不产生 Infinity/NaN（后台 batch 后端永不来帧，此时 done 为 undefined）。
export function speedOf(t, now) {
  const started = Number((t && t.startedAt) || 0)
  const secs = (Number(now) - started) / 1000
  if (!(secs > 0)) return 0
  return Number((t && t.done) || 0) / secs
}

export function etaOf(t, now) {
  const p = percentOf(t)
  if (p === null || p >= 100) return null
  const sp = speedOf(t, now)
  if (!(sp > 0)) return null
  const remain = Number(t.total) - Number(t.done || 0)
  return Math.max(0, Math.round(remain / sp))
}

export function fmtSpeed(bytesPerSec) {
  if (!(bytesPerSec > 0)) return '--'
  const units = ['B/s', 'KB/s', 'MB/s', 'GB/s']
  let v = bytesPerSec, i = 0
  while (v >= 1024 && i < units.length - 1) { v /= 1024; i++ }
  return v.toFixed(v >= 100 || i === 0 ? 0 : 1) + ' ' + units[i]
}

function fmtBytes(bytes) {
  if (!(bytes > 0)) return '0B'
  const units = ['B', 'KB', 'MB', 'GB', 'TB']
  let v = bytes, i = 0
  while (v >= 1024 && i < units.length - 1) { v /= 1024; i++ }
  return v.toFixed(v >= 100 || i === 0 ? 0 : 1) + units[i]
}

// hasProgressFrame：是否收到过进度帧。回退到 batch 旧后端时整批不上报进度（Task 9 评审 I2），
// 因此「没有帧」是常态而不是错误，UI 必须给可用性占位而不是卡在 0%。
export function hasProgressFrame(t) {
  return !!(t && (t.hasProgress || t.phase || t.done !== undefined || t.total !== undefined))
}

// —— 终态决策（评审 I1/I3）——

// outcomeStatus：一次派发的操作结果 → 终态（"终态只由操作结果决定"的唯一落点）。
//  - ok=true（绑定返回 nil = 已提交）⇒ '完成'。**即使 Cancel 返回过 true**（提交已完成的
//    窄窗口）也必须是完成：目标文件已落地，绝不能说成取消/删掉；
//  - 抛错时，只有「确实请求过取消且 Cancel 没失败」才是 '取消'；
//  - Cancel 明确返回 false（未能取消）后，这次失败是**无关失败**，绝不栽给取消（I3）。
export function outcomeStatus({ ok, cancelRequested, cancelFailed } = {}) {
  if (ok) return DONE_TEXT
  if (cancelRequested && !cancelFailed) return CANCELLED_TEXT
  return FAILED_TEXT
}

// finalizeOutcome：终态的**唯一写入口**。只读 rec.outcome（操作结果原文）与 rec.cancelFailed
// （Cancel 的返回值）推导终态。不变式：终态赋值只发生在 queue.js，组件不得自己写 status。
//
// 为什么不是一次性算完（I3 修复轮 2）：操作结果与 Cancel 返回值是两个彼此独立的 promise，
// 谁先到不确定。若操作结果（无关失败，例如 disk full）先于 Cancel 返回 false 到达，
// 当时 cancelFailed 还是 false，只能按「取消」落终态；等 Cancel 的 false 到了必须能**回头修正**
// 成「失败」。所以终态推导是可重入的：Cancel 结果一到就带着新的 cancelFailed 重推一次。
//  - ok=true（绑定返回 nil = 已提交）⇒ 恒「完成」，Cancel 的返回值一律不参与（提交已完成的窄窗口）；
//  - ok=false：cancelRequested && !cancelFailed ⇒「取消」；否则「失败」（含未能取消后的无关失败）。
// 返回「完成」/「失败」/「取消」，调用方据此决定是否清 partPath。
function finalizeOutcome(rec) {
  const status = outcomeStatus({ ok: rec.outcome.ok, cancelRequested: rec.cancelRequested, cancelFailed: rec.cancelFailed })
  rec.status = status
  rec.pendingCancel = false
  if (status === DONE_TEXT) {
    rec.cancelFailed = false
    rec.partPath = '' // 提交后锚点已不存在，不留一个会误导「清理/续传」的路径
  } else {
    // 用 outcome 里保存的**原始**结果重新归一化，绝不能把归一化后的字符串二次归一化
    // （二次 norm 会把 String(err) 多包一层）。
    const error = rec.outcome.error
    rec.reason = String((error && error.message) || error || '')
  }
  return status
}

// applyOutcome：把一次派发的结果写回队列项的**唯一落点**，返回终态。
// SftpView.dispatchTransfer 调用它；单测调用同一个函数，不再是两条路径。
// 先把原始结果存进 rec.outcome，再把终态决策交给 finalizeOutcome（唯一写入口）。
export function applyOutcome(rec, { ok, error } = {}) {
  if (!rec) return ''
  rec.outcome = { ok, error }
  return finalizeOutcome(rec)
}

// applyCancelResult：把 SftpTransferCancel 的返回值落到队列项上的**唯一落点**（I3）。
//  - **cancelOk 锁存（修复轮 3）**：只要任一 Cancel 返回过 true，就认定这是**真取消**并锁存
//    `rec.cancelOk = true`；后到的 Cancel=false 一律当作假信息丢弃，绝不写 cancelFailed，
//    也绝不把真取消翻成「失败」。这直接覆盖评审探测的两条顺序：
//      · C(true) C(false) 然后 M(error) ⇒ 取消（false 被锁存挡下）；
//      · M(error) C(true) C(false)     ⇒ 取消（终态本已推出取消，false 仍被锁存挡下）。
//    它确实可达：GoBackend.Cancel 首次成功后从注册表删除条目，重复/并发第二发必返回 false。
//  - 项仍在飞：
//    · true：锁存 cancelOk、清掉任何先前 false 写的 cancelFailed，保持「取消中…」，终态等传输返回；
//    · false（且尚未锁存）：已提交/未知/从未开始/batch 后端恒 false ⇒ 立刻转成 cancelFailed，
//      UI 如实显示「未能取消」，绝不停在「取消中…」；这次传输后续若失败也不算取消。
//  - 项已是终态（I3 修复轮 2，顺序 B）：若这次 false 发生在操作结果之后，当时终态是按
//    「cancelRequested 且尚未 cancelFailed」推出来的「取消」——那是错的，必须用保存的操作结果
//    + 新的 cancelFailed 重推一次，把「取消」修正成「失败」并配上原始失败原因。
//    反过来：操作已「完成」（ok=true）时 Cancel 的返回值一律无关，绝不改正结果；
//    true 是锁存事实：若终态曾按无关失败推出「失败」，用保存的操作结果重推回「取消」。
// 返回 'cancelling' | 'failed' | 'done'。
export function applyCancelResult(rec, ok) {
  if (!rec) return 'done'
  if (ok) {
    // 锁存真取消事实；先清掉可能由更早的 false 写下的 cancelFailed（false→true 顺序的纠偏）。
    rec.cancelOk = true
    rec.cancelFailed = false
    if (rec.status !== RUNNING_TEXT) {
      // 终态已落：若它是锁存前按「无关失败」推出的「失败」，用真取消事实纠回「取消」。
      if (rec.outcome && !rec.outcome.ok) finalizeOutcome(rec)
      rec.pendingCancel = false
      return 'done'
    }
    rec.pendingCancel = true
    return 'cancelling'
  }
  // ok === false
  if (rec.cancelOk) {
    // 已经真取消过：后到的 false 是重复/并发第二发的假信息，绝不改写终态。
    rec.pendingCancel = false
    return 'done'
  }
  if (rec.status !== RUNNING_TEXT) {
    // 终态只有在「记录过操作结果、且结果不是成功、且这次明确没能取消」时才可能被修正。
    if (rec.outcome && !rec.outcome.ok) {
      rec.cancelFailed = true
      return finalizeOutcome(rec) === FAILED_TEXT ? 'failed' : 'done'
    }
    rec.pendingCancel = false
    return 'done'
  }
  rec.cancelFailed = true
  rec.pendingCancel = false
  return 'failed'
}

// applyBatchCancel：把「取消 rec 所在批次」的意图落到队列上（I2 的唯一落点）。
//  - rec 是 pending（还没派发，永远不会有自己的操作结果）⇒ 它自己立即定「取消」并置
//    batchAborted，绝不派发它，也**绝不**对未注册的 id 调 Cancel（那是假的「取消中」）；
//  - rec 在飞（已派发）⇒ 只置 cancelRequested/pendingCancel，终态等它自己的返回；
//  - rec 之后同批的 pending 项：不再有结果，直接 batchAborted + 「取消」；
//  - rec 之前/别的批次一律不动（别的批次可能在等冲突确认/排队，不能连坐）。
// 返回 { cancelled, inFlight }。
export function applyBatchCancel(transfers, rec) {
  if (!rec) return { cancelled: [], inFlight: false }
  const prefix = String(rec.id || '').split('-')[0] + '-'
  const sameBatch = (o) => o && o !== rec && String(o.id || '').startsWith(prefix)
  const list = Array.isArray(transfers) ? transfers : []
  const idx = list.indexOf(rec)
  const tail = idx >= 0 ? list.slice(idx + 1) : list
  const cancelled = []
  for (const o of tail) {
    if (!sameBatch(o)) continue
    if (o.status !== RUNNING_TEXT || !o.pending) continue
    o.batchAborted = true
    o.status = CANCELLED_TEXT
    o.reason = '已取消，停止后续项'
    cancelled.push(o)
  }
  const clickedPending = rec.status === RUNNING_TEXT && !!rec.pending
  if (clickedPending) {
    rec.batchAborted = true
    rec.status = CANCELLED_TEXT
    rec.reason = '已取消'
    rec.pending = false
    rec.pendingCancel = false
    cancelled.push(rec)
    return { cancelled, inFlight: false }
  }
  rec.cancelRequested = true
  rec.cancelFailed = false
  rec.pendingCancel = true
  return { cancelled, inFlight: true }
}

// shouldDispatch：派发循环的唯一判定。被取消（batchAborted）的项绝不再派发 —— 否则
// dispatchTransfer 开头会把 cancelRequested 清掉并把该项真的发出去（I2）。
export function shouldDispatch(rec) {
  return !!rec && !rec.batchAborted
}

// cancelPendingBatch：中止一批里尚未派发的排队项（如切主机）。终态写入仍只发生在 queue.js。
export function cancelPendingBatch(records, reason = '已取消，停止后续项') {
  const cancelled = []
  for (const r of records || []) {
    if (!r || r.status !== RUNNING_TEXT || !r.pending) continue
    r.batchAborted = true
    r.status = CANCELLED_TEXT
    r.reason = reason
    r.pending = false
    r.pendingCancel = false
    cancelled.push(r)
  }
  return cancelled
}

// abortPendingForHost：主机切换后，作废属于旧主机且尚未派发的排队项（不触碰在飞项：
// 在飞项绑定发起时主机快照，终态由它自己的返回决定）。
export function abortPendingForHost(transfers, currentHost, reason = '已切换主机，停止派发') {
  const stale = (transfers || []).filter((r) => r && r.pending && r.status === RUNNING_TEXT && r.host && r.host !== currentHost)
  return cancelPendingBatch(stale, reason)
}

// hasCancelled：本批是否出现过「取消」终态。
//
// ⚠️ 必须传**整批队列记录**（`runBatch` 里的 `batch`），不能传 `results`：
// `results` 只收集**已派发**的项（`results.push(rec)` 在 `await dispatchTransfer(rec)`
// 之后），而被取消的排队项由 applyBatchCancel 直接写「取消」、随后 shouldDispatch
// 为假使循环 break —— 它们永远进不了 results。用 results 判定会让
// 「取消后整批不写剪贴板」的守卫恒为假（2026-10-13 最终评审抓到的 Critical）。
export function hasCancelled(records) {
  return (records || []).some((r) => !!r && r.status === '取消')
}

// —— 行内渲染决策（评审 I1）——

// rowNote：行内备注。终态文案只由操作结果 + 取消事实决定。
export function rowNote(t) {
  if (!t) return ''
  if (t.status === DONE_TEXT) return t.cancelRequested ? CANCELLED_LATE_TEXT : ''
  if (t.status === SKIPPED_TEXT) return ''
  return t.reason ? String(t.reason) : ''
}

// rowProgressText：行内进度/进行态文案。**所有状态都会调用它**（TransferQueue.vue 的
// v-if 只看文案是否为空），所以下面每条分支都在生产里真的会跑。
// 终态行返回空：状态列已表达；完成行的「取消过晚」由 rowNote 表达。
export function rowProgressText(t) {
  if (!t || t.status !== RUNNING_TEXT) return ''
  if (t.cancelFailed) return CANCEL_FAILED_TEXT
  if (t.pendingCancel) return CANCELLING_TEXT
  if (t.phase === 'scan') return SCANNING_TEXT
  if (!hasProgressFrame(t)) return WAITING_FRAME_TEXT
  // total<0：扫描被文件/时间预算截断的降级上报（Task 12/13）。这不是失败，
  // 也绝不能渲染成 100%：文件数已知就报已完成文件数，否则报未知进度。
  if (!(Number(t.total) > 0)) {
    if (Number(t.filesDone) > 0) return '已完成 ' + fmtNum(t.filesDone) + ' 个文件'
    return UNKNOWN_PROGRESS_TEXT
  }
  const p = percentOf(t)
  return Math.round(p) + '% · ' + fmtBytes(t.done) + '/' + fmtBytes(t.total)
}

function fmtNum(n) {
  return String(Number(n) || 0)
}

// barModel：进度条模型（无帧/未知总量都绝不假装确定进度）。
//  - 非运行中 / 没收到过帧 ⇒ 不画条（只留「等待进度上报…」占位，绝不画卡在 0% 的假条）；
//  - total<=0（未知/降级/0 字节）⇒ 不定条，绝不假装 0% 或 100%（评审 I1(b)(c)）；
//  - 其余 ⇒ 确定宽度。
export function barModel(t) {
  const hidden = { show: false, indeterminate: false, width: null }
  if (!t || t.status !== RUNNING_TEXT) return hidden
  if (!hasProgressFrame(t)) return hidden
  if (!(Number(t.total) > 0)) return { show: true, indeterminate: true, width: null }
  return { show: true, indeterminate: false, width: percentOf(t).toFixed(1) + '%' }
}

// activeActions：处理中项的动作。legacy 四参面的队列项没有 id（绑定首参是 host，
// 取消表里也没有它），Cancel("") 恒 false，所以绝不能给它取消按钮（Task 10/13 裁决）。
export function activeActions(t) {
  if (!t || t.status !== RUNNING_TEXT) return []
  if (!t.id) return []
  return ['cancel']
}

// failedActions：失败/取消项的动作表。
//  - 无 id 的 legacy 记录（removeSelected / onMoveDrop / 系统拖入 copy）没有可重试的
//    绑定身份：retryItem/resumeItem 都会 early-return，画出来就是死按钮（评审 I4）⇒ 不给动作；
//  - PartPath 为空（例如树预扫描失败，根本没有临时文件）⇒ 只给重试，不给续传/清理。
//  - 目录项无单文件锚点 ⇒ 不给续传（目录级续传是 P3.1）；有 partPath 时仍可清理。
export function failedActions(t) {
  if (!t || (t.status !== FAILED_TEXT && t.status !== CANCELLED_TEXT)) return []
  if (!t.id) return []
  if (!t.partPath) return ['retry']
  const out = ['retry']
  if (!t.isDir) out.push('resume')
  // 清理取决于 partPath 而不是 isDir：目录项没有单文件锚点，自然不会进这里。
  out.push('clean')
  return out
}

// applyProgress：把一帧 sftp:transfer-progress 载荷按 id 落到队列项上，返回是否命中。
//  - 未知 id / 空 frame 忽略；
//  - 终态项不再被迟到帧改写（帧可能晚于绑定返回）；
//  - 空 partPath 不覆盖已保存的锚点（续传/清理都靠它）。
export function applyProgress(transfers, frame) {
  if (!frame || !frame.id || !Array.isArray(transfers)) return false
  const rec = transfers.find((x) => x && x.id === frame.id)
  if (!rec) return false
  if (rec.status !== RUNNING_TEXT) return false
  if (frame.done !== undefined) rec.done = frame.done
  if (frame.total !== undefined) rec.total = frame.total
  if (frame.filesDone !== undefined) rec.filesDone = frame.filesDone
  if (frame.filesTotal !== undefined) rec.filesTotal = frame.filesTotal
  if (frame.phase !== undefined) rec.phase = frame.phase
  if (frame.name !== undefined) rec.progressName = frame.name
  if (frame.partPath) rec.partPath = frame.partPath
  rec.hasProgress = true
  return true
}
