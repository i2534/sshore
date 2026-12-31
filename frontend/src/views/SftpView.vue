<script setup>
import { ref, reactive, computed, watch, onMounted, onUnmounted, onActivated, onDeactivated } from 'vue'
import { ListHosts, SftpList, SftpGet, SftpGetDir, SftpPut, SftpPutRecursive, SftpRemoveRecursive, SftpMove, SftpRemove, SftpMkdir, SftpRename, SftpConnect, SftpDisconnect, SftpConnected, SftpProbe, SftpTransferCancel, ListLocal, DeleteLocal, MkdirLocal, RenameLocal, StatLocal, PickLocalFile, CopyLocal, StatPaths, Cwd, SftpHome, ClipboardFileSupport, ClipboardTempDir, CopyFilesToClipboard } from '../../wailsjs/go/app/App'
import { useLogStore } from '../stores/logs'
import { useLocationsStore } from '../stores/locations'
import { useSftpUIStore } from '../stores/sftpui'
import SearchOverlay from '../components/SearchOverlay.vue'
import FilePane from '../components/FilePane.vue'
import TransferQueue from '../components/TransferQueue.vue'
import LogPanel from '../components/LogPanel.vue'
import ContextMenu from '../components/ContextMenu.vue'
import MenuSubmenu from '../components/MenuSubmenu.vue'
import AppDialog from '../components/AppDialog.vue'
import ConflictDialog from '../components/ConflictDialog.vue'
import AppIcon from '../components/AppIcon.vue'
import * as sel from '../utils/selection'
import { copyTargetNames, copyPayload } from '../utils/copy'
import { join as localJoin, parentOf as localParent, joinRel, splitPath, validateEntryName } from '../utils/localpath'
import { actionFor } from '../utils/keys'
import { clampLogHeight, LOG_DEFAULT_H } from '../utils/logpane'
import { planTasks, classify, applyPolicy, needsConfirm, summarize, copyName, nextTransferSeq, transferID } from '../utils/batch'
import { failureText, isInternalTempName, applyProgress, TRANSFER_PROGRESS_EVENT,
  applyOutcome, applyCancelResult, applyBatchCancel, shouldDispatch, hasCancelled,
  pushTransfer, cancelPendingBatch, abortPendingForHost } from '../utils/queue'
import { payloadFor, payloadFromDragEvent, DRAG_MIME, pickDropPane, canDropInto } from '../utils/dnd'
import { setSystemDropHandler } from '../utils/systemDrop'
import { EventsOn } from '../../wailsjs/runtime/runtime'
import { resolvePathInput, REMOTE_HOME } from '../utils/pathbar'
import { resolveRemoteTarget, expandRemoteTilde, posixJoin, posixParentOf } from '../utils/remotepath'
import { BOTTOM_TAB_DEBOUNCE_MS, shouldReplacePending, isTransferSummaryLog } from '../utils/bottomtab'
import { useConfirmDialog } from '../composables/useConfirmDialog'
import { useVerticalSplitter } from '../composables/useVerticalSplitter'
import { useSftpConnection } from '../composables/useSftpConnection'
import { useSftpTransfers } from '../composables/useSftpTransfers'
import { useSftpOperations } from '../composables/useSftpOperations'
// 说明：StatPaths / CopyLocal / SftpMove / ListLocal / RenameLocal 已在既有 import 行里，
// 这里**不重复声明**（重复 import 同名标识符会让 vite build 直接 SyntaxError）。

const logStore = useLogStore()
const locations = useLocationsStore()
// 最后路径/排序的持久化 store（T7）：启动恢复、落点决策、排序写入的唯一真源。
const sftpui = useSftpUIStore()
// 浮层 watch 没有 immediate ⇒ visible 初值必须是 false，只由用户动作置 true。
const search = reactive({ visible: false, pane: 'remote' })
const hosts = ref([])
const host = ref('')

// remote pane — start at filesystem root so '..' can navigate the whole tree
const remotePath = ref('/')
const remoteItems = ref([])
const remoteSelection = reactive(sel.createSelection())
const remoteVisible = ref([])
const remoteLoading = ref(false)

// local pane — start at cwd so '..' can navigate up to '/'
const localPath = ref('')
const localItems = ref([])
const localSelection = reactive(sel.createSelection())
const localVisible = ref([])
const localLoading = ref(false)

// 键盘分派与批量动作归属的面板（由 FilePane 的 @focus 维护）
const focusedPane = ref('remote')
// shared "show hidden files" toggle (both panes)
const showAll = ref(false)

// explicit connect/disconnect state for the remote host
const connected = ref(false)
const pendingPath = ref('')
const pendingHome = ref(false)

// 进度订阅的退订函数：KeepAlive 下 setup 只跑一次，必须成对挂摘
let offProgress = null

// 面板不显示我们自己的临时文件（.sshore-sftppart-*，含 backup 名）。
const visibleRemoteItems = computed(() => (remoteItems.value || []).filter((it) => !isInternalTempName(it.name)))
const visibleLocalItems = computed(() => (localItems.value || []).filter((it) => !isInternalTempName(it.name)))

// context menu state
const menu = ref({ visible: false, x: 0, y: 0, pane: 'remote', item: null })
function closeMenu() { menu.value.visible = false }
function outsideClick() { closeMenu() }

// modal dialog state (replaces native window.confirm/prompt)
const { dialog, openConfirm, openPrompt, onDialogOk, onDialogCancel } = useConfirmDialog()

// vertical splitter state & handlers
const { logHeight, onSplitterDown, onSplitterMove, onSplitterUp, onSplitterKey } = useVerticalSplitter(LOG_DEFAULT_H)

// remote pane request sequence：任何新请求或切换主机都自增，过期响应直接丢弃（M3）。
let remoteSeq = 0
function bumpRemoteSeq() { return ++remoteSeq }

async function loadHosts() {
  try { hosts.value = (await ListHosts()) || [] } catch (e) { err(e) }
  if (hosts.value.length && !host.value) host.value = hosts.value[0]
}
async function err(e) {
  logStore.add({ source_id: 'sftp', source_type: 'sftp', level: 'error', message: String(e), ts: new Date().toISOString() })
}
async function warn(msg) {
  logStore.add({ source_id: 'sftp', source_type: 'sftp', level: 'warn', message: String(msg), ts: new Date().toISOString() })
}
async function info(msg) {
  logStore.add({ source_id: 'sftp', source_type: 'sftp', level: 'info', message: String(msg), ts: new Date().toISOString() })
}

// Forward references populated right after composables initialize (avoids TDZ).
let remoteOpFailed = async () => {}

const {
  transfers, now, conflict, bottomTab,
  runningTransferCount, failedTransferCount,
  requestBottomTab, selectBottomTab, cancelPendingBottomTab,
  startClock, stopClock, onTransferProgress,
  askConflict, onConflictConfirm, onConflictCancel,
  dispatchTransfer, cancelTransfer, retryItem, resumeItem, cleanItem,
  runBatch, copyFailures,
} = useSftpTransfers({
  host,
  connected,
  localSelection,
  remoteSelection,
  visibleLocalItems,
  visibleRemoteItems,
  visibleFor: (pane) => visibleFor(pane),
  hiddenSelectedCount: (s, v) => hiddenSelectedCount(s, v),
  loadLocal: () => loadLocal(),
  loadRemote: () => loadRemote(),
  remoteOpFailed: (e, h) => remoteOpFailed(e, h),
  logStore,
  sel,
  err,
  bindings: { SftpGet, SftpGetDir, SftpPut, SftpPutRecursive, SftpTransferCancel, DeleteLocal, SftpRemove },
})

const conn = useSftpConnection({
  host,
  connected,
  pendingPath,
  pendingHome,
  remotePath,
  remoteItems,
  remoteSelection,
  remoteLoading,
  transfers,
  sftpui,
  locations,
  sel,
  abortPendingForHost,
  fetchRemote,
  loadRemote,
  bumpRemoteSeq,
  err,
  warn,
  info,
  bindings: { SftpConnect, SftpDisconnect, SftpConnected, SftpHome, SftpProbe },
})
remoteOpFailed = conn.remoteOpFailed
const { probeTimed, verifyRemote, recoverConnection, onHostChange, connect, disconnect, syncConnection } = conn

const {
  clipboardFileSupport, COPY_ITEMS, copyText, copyFilesAsObjects,
  removeSelected, renameItem, mkdirIn, uploadPicked,
} = useSftpOperations({
  host,
  connected,
  localPath,
  remotePath,
  visibleRemoteItems,
  menu,
  transfers,
  itemsFor: (pane) => itemsFor(pane),
  visibleFor: (pane) => visibleFor(pane),
  selectionFor: (pane) => selectionFor(pane),
  hiddenSelectedCount: (s, v) => hiddenSelectedCount(s, v),
  openConfirm,
  openPrompt,
  closeMenu,
  loadLocal: () => loadLocal(),
  loadRemote: () => loadRemote(),
  runBatch,
  dispatchTransfer,
  remoteOpFailed: (e, h) => remoteOpFailed(e, h),
  sel,
  err,
  info,
  bindings: { CopyFilesToClipboard, ClipboardTempDir, DeleteLocal, SftpRemoveRecursive, RenameLocal, SftpRename, MkdirLocal, SftpMkdir, PickLocalFile, StatLocal },
})

// 取列表的**裸函数**：只做「取列表 + 抛错」（spec §6.5）。
async function fetchRemote(target, h = host.value) {
  return (await SftpList(h, '', target || '/')) || []
}

async function loadRemote() {
  const h = host.value
  if (!h) return
  const target = remotePath.value || '/'
  const prevPath = remotePath.value
  const prevItems = remoteItems.value
  const seq = ++remoteSeq
  remoteLoading.value = true
  try {
    const items = await fetchRemote(target, h)
    if (seq !== remoteSeq || host.value !== h) return // 已被更新请求/切主机取代则丢弃
    remoteItems.value = items
    // 审核 F10：双击进目录（openRemote）与工具栏刷新都只经这里，不补记则最常用的手势
    // 永远不写 last_remote_dirs（本地侧 loadLocal 本来就记，这正是两侧不对称的来源）。
    // 不增加写盘：locations.addRemoteRecent 有队首短路，记录无变化时不发 IPC。
    // 记账独立兜错（顺序不变：取列表成功后才记，且同受 seq 守卫）：写盘失败是本地 IO
    // 故障、不是链路信号，混进外层 catch 会把"后端写盘失败"误诊成"连接已断"，白跑一次探活/重连。
    try { await locations.addRemoteRecent(h, target) } catch (e) { err(e) }
  }
  // 审核 F5：本轮语义变更 —— 记原文 + 一次探活复核（可能自愈），不再只是 err(e)。
  // 故意不 await：探活最多 15s，await 会把 loading 与调用方（如 runBatch 收尾）一起拖住。
  // 但"不 await"绝不能变成"外泄 rejection"：调用点（openRemote / 工具栏刷新 / removeSelected…）
  // 都不接住 loadRemote()，这里同步抛出（T13 落地 remoteOpFailed 之前它是未定义标识符）就会
  // 直接变成 unhandled rejection。故把调用放进一条内部已终结的 Promise 链，rejection 一律落进 err。
  catch (e) {
    if (seq === remoteSeq && host.value === h) {
      remotePath.value = prevPath
      remoteItems.value = prevItems
      void Promise.resolve().then(() => remoteOpFailed(e, h)).catch(err)
    }
  }
  finally { if (seq === remoteSeq) remoteLoading.value = false }
}

// 排序状态上收（§7.3）：FilePane 只 emit「下一个方向」，父层只负责持久化 ——
// 绝不在父层再取反（T9 交接：payload.dir 已经是目标方向），否则每次点击都翻转方向。
async function onSort(pane, { key, dir }) {
  try { await sftpui.setSort(pane, key, dir) } catch (e) { err(e) }
}

// Host dropdown change / connect / disconnect are provided by useSftpConnection.

// 乐观提交 + 失败整体回滚：输入框立刻反映用户输入，打不开时路径与目录内容一起复原，
// 并把后端原始错误写进日志面板（用户看得见，不是"点了没反应"）。
// 本地也要自己的请求序号：乐观提交引入了回滚，慢的失败响应若晚于更晚的成功返回，
// 就会把目录回滚成旧值（远程早有 remoteSeq 守这件事，本地原来没有回滚所以不需要）。
let localSeq = 0

async function goLocal(target) {
  const prevPath = localPath.value
  const prevItems = localItems.value
  const seq = ++localSeq
  localPath.value = target
  localLoading.value = true
  try {
    const items = await fetchLocal(target || '/')
    if (seq !== localSeq) return false
    localItems.value = items
    sel.clear(localSelection)
    // 同 goRemote：记账失败不得触发本地面板回滚。
    try { await locations.addLocalRecent(target) } catch (e) { err(e) }
    return true
  } catch (e) {
    if (seq !== localSeq) return false
    localPath.value = prevPath
    localItems.value = prevItems
    err('无法打开 ' + target + '：' + String((e && e.message) || e))
    return false
  } finally { if (seq === localSeq) localLoading.value = false }
}

// 远程同形；remoteSeq 的过期丢弃语义与 loadRemote 保持一致（旧主机的响应不得污染当前视图）。
async function goRemote(target) {
  const h = host.value
  if (!h) return false
  const prevPath = remotePath.value
  const prevItems = remoteItems.value
  const seq = ++remoteSeq
  remotePath.value = target
  remoteLoading.value = true
  try {
    const items = await fetchRemote(target || '/', h)
    if (seq !== remoteSeq || host.value !== h) return false
    remoteItems.value = items
    sel.clear(remoteSelection)
    // 同 connect：记账失败不得触发导航回滚或探活（否则「写盘失败」会被记成「导航失败 + 链路失效」）。
    try { await locations.addRemoteRecent(h, target) } catch (e) { err(e) }
    return true
  } catch (e) {
    if (seq !== remoteSeq || host.value !== h) return false
    remotePath.value = prevPath
    remoteItems.value = prevItems
    // §8.4 第 4 项：远程导航失败是"链路可能已失效"的信号之一（D14）⇒ 交给统一归口记原文 + 复核。
    await remoteOpFailed(e, h)
    return false
  } finally { if (seq === remoteSeq) remoteLoading.value = false }
}

// 远程「主目录」：未连接时置**显式标志** pendingHome 再 connect()（D15：不再用
// "清空 pendingPath"表达 home，否则记忆路径会把它截胡），已连接则直接解析 SftpHome 后跳转。
// 行为变化（有意）：home 也会记入「最近」。
async function goRemoteHome() {
  if (!host.value) { err('请先选择主机'); return }
  const h = host.value
  if (!connected.value) { pendingHome.value = true; await connect(); return }
  let home = '/'
  // §8.4 第 5 项：SftpHome 是纯远程调用，失败同样要复核（它是用户点的动作，不是状态查询）。
  try { home = await SftpHome(h) } catch (e) { await remoteOpFailed(e, h); return }
  if (host.value !== h) return
  return goRemote(home)
}

async function goRemoteTilde(path) {
  if (!host.value) { err('请先选择主机'); return }
  const h = host.value
  if (!connected.value) { pendingPath.value = path; await connect(); return }
  let home = '/'
  try { home = await SftpHome(h) } catch (e) { await remoteOpFailed(e, h); return }
  if (host.value !== h) return
  return goRemote(expandRemoteTilde(path, home))
}

// 面板头路径栏提交（唯一入口是 FilePane 的 @navigate）。
async function onNavigate(pane, raw) {
  const r = resolvePathInput({
    pane, raw,
    hasHost: !!host.value,
    connected: connected.value,
    current: pane === 'local' ? localPath.value : remotePath.value,
  })
  if (r.kind === 'noop') {
    if (r.reason === 'no-host') err('请先选择主机')
    else if (r.reason === 'local-home') err('本地路径不支持 ~ 写法，请填绝对路径')
    return
  }
  if (r.kind === 'home') return goRemoteHome()
  if (r.kind === 'connect') {
    const h = host.value
    pendingPath.value = r.path
    await connect()
    // connect() 失败时不改 remotePath、也不清 pendingPath（SftpView.vue:254-257 的既有行为）。
    // 残留的 pendingPath 会让**下一次**成功连接落到上次失败的目录，所以这里显式清掉。
    if (host.value === h && pendingPath.value === r.path) pendingPath.value = ''
    return
  }
  if (pane === 'local') return goLocal(r.path)
  if (r.path.startsWith(REMOTE_HOME + '/')) return goRemoteTilde(r.path)
  return goRemote(r.path)
}

// 面板头「📍 位置」选中一项：本地面板直接跳转；远程面板同机已连接则直接跳转，
// 未连接则记入 pendingPath 后交给既有的 connect()（它内部消费 pendingPath）。
async function pickPosition(pane, path) {
  if (pane === 'local') return goLocal(path)
  if (path === REMOTE_HOME) return goRemoteHome()
  if (path.startsWith(REMOTE_HOME + '/')) return goRemoteTilde(path)
  if (host.value && connected.value) return goRemote(path)
  pendingPath.value = path
  await connect()
}

// 当前目录是否已收藏：本地面板看书签 scope=local，远程面板还要匹配当前主机。
function bookmarkedFor(pane) {
  const p = pane === 'local' ? localPath.value : remotePath.value
  return locations.bookmarks.some((b) =>
    b.path === p && (pane === 'local' ? b.scope === 'local' : (b.scope === 'remote' && b.host === host.value)))
}

let bookmarkBusy = false
async function toggleBookmark(pane) {
  // 双去重之一（另一重在 locations store）：写盘在途时忽略重复点击，
  // 避免并发 AddBookmark 在内存列表里叠出两条相同书签。
  if (bookmarkBusy) return
  const p = pane === 'local' ? localPath.value : remotePath.value
  if (!p) return
  const h = host.value
  bookmarkBusy = true
  try {
    const existing = locations.bookmarks.find((b) =>
      b.path === p && (pane === 'local' ? b.scope === 'local' : (b.scope === 'remote' && b.host === h)))
    if (existing) await locations.removeBookmark(existing.scope, existing.host, existing.path)
    else await locations.addBookmark({ name: p, scope: pane, host: pane === 'remote' ? h : '', path: p })
  } catch (e) {
    err(e)
  } finally {
    bookmarkBusy = false
  }
}

// 双击深搜结果 → 跳到所在目录并选中该项
async function openHit(hit) {
  // hit.path 是**根相对路径**且后端已 filepath.ToSlash（恒用 '/' 分隔）；
  // 本地拼回绝对路径时要按基目录的风格输出分隔符（Windows 上是 '\\'）。
  const { dir, name } = splitPath(hit.path)
  if (search.pane === 'local') {
    const target = dir ? joinRel(localPath.value, dir) : localPath.value
    const ok = await goLocal(target)
    if (!ok) return
    if (name) sel.single(localSelection, name)
  } else {
    const h = host.value
    if (!h) return
    // 远程必须继续用 POSIX 助手：sepOf() 只要发现路径里有反斜杠就返回 '\'，
    // 而远端路径里出现反斜杠是合法的（文件名），joinRel 会产出混合分隔符。
    const target = dir ? posixJoin(remotePath.value, dir) : remotePath.value
    const ok = await goRemote(target)
    if (!ok) return
    if (name) sel.single(remoteSelection, name)
  }
  search.visible = false
}

// 取列表的裸函数（与 fetchRemote 同构）：只取列表并抛错，序号/loading/recent 留在调用方。
async function fetchLocal(target) {
  return (await ListLocal(target || '/')) || []
}

async function loadLocal() {
  const target = localPath.value || '/'
  const prevPath = localPath.value
  const prevItems = localItems.value
  const seq = ++localSeq // 与 goLocal 共用序号：任何更新的本地加载都会先作废在途 goLocal，其失败回滚不再发生
  localLoading.value = true
  try {
    const items = await fetchLocal(target)
    if (seq !== localSeq) return // 已被更新请求取代则丢弃
    localItems.value = items
    try { await locations.addLocalRecent(localPath.value) } catch (e) { err(e) } // 只在成功时记；条数上限由后端负责
  }
  catch (e) {
    if (seq !== localSeq) return // 过期请求的错误不得污染更新的导航
    localPath.value = prevPath // 加载失败回滚路径/列表，保持二者同源
    localItems.value = prevItems
    err(e)
  }
  finally { if (seq === localSeq) localLoading.value = false }
}

// 工具栏「刷新」刷**两侧**（spec §5.1）：本地半边总能刷 —— 未连接时也要能刷出本地变化（§5.4），
// 所以工具栏按钮上的 :disabled 必须去掉（本地面板不依赖远程连接）。远程半边只在已连接时刷。
// Promise.all 并发；两侧各自的 localSeq/remoteSeq 继续负责丢弃过期响应（连点不会串）。
async function refreshAll() {
  const jobs = [loadLocal()]
  if (connected.value) jobs.push(loadRemote())
  await Promise.all(jobs)
}

// 右键「刷新」只刷**本面板**（spec §5.1）：两个面板共用这一个函数，面板由 menu.pane 带进来。
// 远程面板未连接时静默跳过（与 refreshAll 的远程半边同语义）。
async function refreshPane(pane) {
  if (pane === 'local') return loadLocal()
  if (!connected.value) return
  return loadRemote()
}

function openRemote(it) {
  if (!it) return
  if (it.name === '..') return goRemote(posixParentOf(remotePath.value))
  if (!it.isDir) return
  return goRemote(posixJoin(remotePath.value, it.name))
}
function openLocal(it) {
  if (!it) return
  if (it.name === '..') return goLocal(localParent(localPath.value))
  if (!it.isDir) return
  return goLocal(localJoin(localPath.value, it.name))
}

// item === null 表示"空白/面板级"右键（FilePane 的空白背景与 '..' 行都发 null），
// 菜单矩阵由下面的 menuHasItem 单一判据切换。这里**不动选中集合**：
// 空白右键不清空已有选中（spec §5.3 / 验收 B1），刷新也不改选中（§5.1）。
function showMenu(pane, { item, event }) {
  const rect = window.innerWidth
  // V8：Y 也要夹取，否则底部右键溢出视口。菜单高度不定，按最多 6 行（远程文件行：
  // 下载/上传/复制/重命名/删除/刷新）× 约 32px 行高（button padding 6px×2 + 文本约 20px）
  // 加菜单内边距/边框，保守取 240px 当高度上限 —— 与 X 的 180px（min-width 160 + 余量）同风格。
  const menuH = 240
  menu.value = {
    visible: true,
    x: Math.min(event.clientX, rect - 180),
    y: Math.min(event.clientY, window.innerHeight - menuH),
    pane,
    item,
  }
}

// 菜单矩阵的**唯一**选中判据（spec §5.3）：'..' 行按"无选中"处理（走面板级菜单）。
// 模板只用它切"空白/面板级"与"文件行"两个分支，不得在模板里散算 menu.item。
const menuHasItem = computed(() => !!(menu.value.item && menu.value.item.name !== '..'))

// 置灰的**唯一**判据（spec §5.3 / 审核 F3、FF5）：某动作是否需要远程连接 —— 判据是"动作"
// 而不是"面板"，因为本地面板的「上传文件…/上传到远程」落点同样是 remotePath。
// 模板里以 v-for 把返回值接成别名 remoteDep，统一写 `remoteDep && !connected`
// （模板内 ref 自动解包；写成 connected.value 会恒为 undefined ⇒ 置灰静默失效）。
function remoteDepFor(name) {
  return menu.value.pane === 'remote' || name === 'upload' || name === 'upload-picked'
}

function itemsFor(pane) { return pane === 'remote' ? remoteItems.value : localItems.value }
function visibleFor(pane) { return pane === 'remote' ? remoteVisible.value : localVisible.value }
function selectionFor(pane) { return pane === 'remote' ? remoteSelection : localSelection }

// 用可见集合（@visible 上抛的 showAll ∩ filter 结果）而不是原始 items：
// 原始 items 里包含被过滤隐藏的 dotfile，拿它当可见集会把计数恒算成 0（spec 决策 15 / §8.1）。
function hiddenSelectedCount(selection, visibleKeys) {
  const vis = new Set(visibleKeys || [])
  let n = 0
  for (const k of selection.keys) if (!vis.has(k)) n++
  return n
}
function hiddenFor(pane) { return hiddenSelectedCount(selectionFor(pane), visibleFor(pane)) }

// 面板头「已选 N 项 ▾」的动作表：语义按面板决定，面板本身不懂（spec §6.2）。
function actionsFor(pane) {
  const s = selectionFor(pane)
  const n = s.keys.size
  // 全选/清空已移到过滤栏的可见按钮（唯一入口），菜单 tail 里不再重复。
  const tail = [
    { name: 'rename', label: '重命名', disabled: n !== 1 },
    { name: 'remove', label: '删除 (' + n + ')' },
  ]
  if (n === 0 && pane === 'remote') return tail
  const head = pane === 'remote'
    ? [{ name: 'download', label: '下载到本地 (' + n + ')' }]
    // 第三个入口也要与右键菜单同口径（spec §5.3 / 审核 FF5/F3）：本地面板的 upload/upload-picked
    // 落点是 remotePath，未连接时置灰。`connected` 在 script 里是 ref —— 必须写 .value，
    // 写 `!connected` 恒 false（ref 对象恒真），置灰会静默失效。
    : [{ name: 'upload', label: '上传到远程 (' + n + ')', disabled: !connected.value },
       { name: 'upload-picked', label: '上传文件…', disabled: !connected.value }]
  return head.concat(tail)
}

function onPaneAction(pane, name) {
  const s = selectionFor(pane)
  // 过滤栏三按钮走的就是这条既有链路，两支必须保留（只删了菜单项，没删分派）。
  if (name === 'select-all') return sel.all(s, visibleFor(pane))
  if (name === 'invert') return sel.invert(s, visibleFor(pane))
  if (name === 'clear') return sel.clear(s)
  if (name === 'remove') return removeSelected(pane)
  if (name === 'upload-picked') return uploadPicked()
  if (name === 'rename') return renameItem(pane, itemsFor(pane).find((it) => s.keys.has(it.name)))
  if (name === 'download' || name === 'upload') return runBatchFor(pane, name)
}

function runBatchFor(pane, name) {
  const s = selectionFor(pane)
  const names = [...s.keys]
  if (!names.length) return null
  if (name === 'download') {
    return runBatch({ direction: 'download', names, sourceDir: remotePath.value, targetDir: localPath.value || '/', sourceItems: visibleRemoteItems.value })
  }
  // 上传只可能来自本地面板（远程面板没有上传入口，spec §6.2）
  return runBatch({ direction: 'upload', names, sourceDir: localPath.value || '/', targetDir: remotePath.value, sourceItems: visibleLocalItems.value })
}

function onSelect(pane, { item, event }) {
  const s = selectionFor(pane)
  const vis = visibleFor(pane)
  focusedPane.value = pane
  if (event && (event.ctrlKey || event.metaKey)) sel.toggle(s, item.name)
  else if (event && event.shiftKey) sel.rangeTo(s, vis, item.name)
  else sel.single(s, item.name)
}

const SELECTION_DEPENDENT = ['download', 'upload', 'remove', 'rename']

// 右键菜单：download/upload/remove 走批量入口（右键项不在集合内时先 single()，与 §3 决策 5 一致）。
async function doAction(name) {
  const pane = menu.value.pane
  // refresh 必须最先返回（spec §5.1 / 审核 FF6）：若走下面的单项选中，多选会被悄悄收成一项，
  // 直接违反"刷新保留选中"。这里不读 item、也不改 names。
  if (name === 'refresh') { closeMenu(); return refreshPane(pane) }
  // 复制三项同样必须在这里返回（在 sel.single 之前）：它们自己算作用集合，
  // 且**不得**改变选中集——复制是只读动作（设计 §3.3）。
  if (name === 'copy-name' || name === 'copy-path' || name === 'copy-file') {
    const names = copyTargetNames(selectionFor(pane), menu.value.item, visibleFor(pane))
    closeMenu()
    return name === 'copy-file' ? copyFilesAsObjects(pane, names) : copyText(pane, names, name)
  }
  const s = selectionFor(pane)
  const it = menu.value.item
  if (it && it.name !== '..' && !sel.isSelected(s, it.name)) sel.single(s, it.name)
  const names = [...s.keys]
  if (SELECTION_DEPENDENT.includes(name) && !names.length) return
  // 空白/面板级菜单的「⬆ 上传文件…」（spec §5.3）：upload-picked 天然无选中，不在
  // SELECTION_DEPENDENT 内，所以防御之后必须**补上这条分派** —— 它的既有出口只有
  // onPaneAction（FilePane 的动作表链路），右键菜单走的是 doAction，缺分派就成了死按钮
  // （先 closeMenu() 再"什么都没发生"）。形态与上面的 refresh 分支同构（复核 Important）。
  if (name === 'upload-picked') { closeMenu(); return uploadPicked() }
  const sourceDir = pane === 'remote' ? remotePath.value : (localPath.value || '/')
  const targetDir = pane === 'remote' ? (localPath.value || '/') : remotePath.value
  const sourceItems = itemsFor(pane)
  closeMenu()
  const gesture = names.length === 1 ? 'single' : 'batch'
  if (name === 'download') return runBatch({ direction: 'download', names, sourceDir, targetDir, sourceItems, gesture })
  // 上传按面板分派（spec §6.2：远程面板的动作表里没有"上传"项）：
  // 远程面板右键的「上传…」语义 = 选本地文件上传，沿用既有 PickLocalFile 行为；
  // 只有本地面板的「上传到远程」才是"上传选中项"。
  // 绝不能用远程 names + 本地 sourceDir 去跑 runBatch：那会把远端路径当本地源执行 SftpPut。
  if (name === 'upload') {
    if (pane === 'remote') return uploadPicked()
    return runBatch({ direction: 'upload', names, sourceDir: localPath.value || '/', targetDir: remotePath.value, sourceItems: visibleLocalItems.value, gesture })
  }
  if (name === 'remove') return removeSelected(pane)
  return legacyAction(name, pane, it)
}

// rename / mkdir 仍是单项手势，保持原有实现：
function legacyAction(name, pane, it) {
  if (name === 'rename') return renameItem(pane, it)
  if (name === 'mkdir') return mkdirIn(pane)
}

function onKeydown(ev) {
  // 任意 .ui-overlay 打开时（如 SettingsDialog）快捷键不得穿透到弹窗背后（H12）。
  if (document.querySelector('.ui-overlay')) return
  // 模态框打开期间（AppDialog/ConflictDialog/SearchOverlay）底层文件键盘动作全部隔离：
  // 即使焦点意外留在列表上，Delete/Ctrl+A 也不得触发新的确认框覆盖 dialogResolve。
  if (dialog.value.visible || conflict.visible || search.visible) return
  const action = actionFor(ev)
  if (!action) return
  const s = selectionFor(focusedPane.value)
  const vis = visibleFor(focusedPane.value)
  if (action === 'delete') { ev.preventDefault(); removeSelected(focusedPane.value) }
  else if (action === 'select-all') { ev.preventDefault(); sel.all(s, vis) }
  // Shift+↑/↓：以 anchor 为起点、cursor 为游标扩展区间（Ctrl+A 后可从末尾逐格收窄）。
  else if (action === 'extend-up') { ev.preventDefault(); sel.extend(s, vis, -1) }
  else if (action === 'extend-down') { ev.preventDefault(); sel.extend(s, vis, 1) }
  else if (action === 'escape') { sel.clear(s) }
}

// ===== 拖拽：拖起 =====
function onDragStart(pane, { item, event }) {
  const s = selectionFor(pane)
  if (!sel.isSelected(s, item.name)) sel.single(s, item.name)
  event.dataTransfer.effectAllowed = 'copyMove'
  event.dataTransfer.setData(DRAG_MIME, payloadFor(pane, [...s.keys]))
}

// ===== 路径①②：面板互拖（落到面板空白处 = 投递到对方当前目录）=====
async function onPaneDrop(targetPane, { event }) {
  // 高亮必须随 drop 消失，否则面板会一直挂着虚线框（真机截图暴露过）。
  hoverPane.value = null
  // 落点回退记录：drop 命中的面板也记一次（真机上外部拖入的 drop 并不总会到达面板空白区，
  // 主要来源仍是 dragover，见 noteDropPane）。
  noteDropPane(targetPane)
  // 事件形状由 dnd.test.js + sftpDropWiring.test.js 双向钉住：模板必须传 { event: $event }。
  const payload = payloadFromDragEvent(event)
  if (!payload || payload.pane === targetPane) return
  const guard = canDropInto({ sourcePane: payload.pane, targetPane, item: { isDir: true }, connected: connected.value })
  if (!guard.ok) { err(guard.reason); return }
  const gesture = payload.names.length === 1 ? 'single' : 'batch'
  if (payload.pane === 'remote') {
    await runBatch({ direction: 'download', names: payload.names, sourceDir: remotePath.value, targetDir: localPath.value, sourceItems: visibleRemoteItems.value, gesture })
  } else {
    await runBatch({ direction: 'upload', names: payload.names, sourceDir: localPath.value, targetDir: remotePath.value, sourceItems: visibleLocalItems.value, gesture })
  }
}

// ===== 路径④：面板内移动到子目录行 =====
async function onMoveDrop(pane, { item, event }) {
  const payload = payloadFromDragEvent(event)
  if (!payload || payload.pane !== pane || !payload.names.length) return
  if (!item.isDir) { err('只能放到目录上'); return }
  // 发起时快照主机与源目录；本地路径一律走 localpath.join，Windows 上不再硬拼 '/'。
  const h = host.value
  const base = pane === 'local' ? (localPath.value || '/') : remotePath.value
  const joinFn = pane === 'local' ? localJoin : posixJoin
  const targetDir = joinFn(base, item.name)
  const sourceIsDir = (itemsFor(pane) || []).reduce((m, it) => (m[it.name] = it.isDir, m), {})
  // 非法落点（自嵌套 / 拖到目录自己那一行）必须在发请求前拒绝
  for (const n of payload.names) {
    const guard = canDropInto({ sourcePane: pane, targetPane: pane, item: { name: n, isDir: true }, sourceDir: base, targetDir: joinFn(targetDir, n), connected: connected.value })
    if (!guard.ok) { err(guard.reason); return }
  }
  // 目标子目录内容未加载 → 先按需加载一次再判重（spec 决策 25）；Windows 上
  // os.Rename 目标存在会直接失败，所以必须走同一套冲突策略而不是硬干。
  //
  // §8.4 第 10 项（审核 FF2）：这段加载原本在 try **之外**（唯一的 try 在下面的移动循环里）
  // ⇒ 死链时 onMoveDrop 直接 reject，没有任何调用点接住它：无日志、无自愈、unhandled rejection。
  // 把"目标子目录列表加载 + 冲突询问"一起纳入 try。
  let run = []
  let skipped = []
  try {
    const targetItems = pane === 'local'
      ? await ListLocal(targetDir)
      : await SftpList(h, '', targetDir)
    if (pane === 'remote' && host.value !== h) return // 加载目标目录期间切主机：作废本次移动
    const existing = (targetItems || []).map((it) => it.name)
    const targetIsDir = (targetItems || []).reduce((m, it) => (m[it.name] = it.isDir, m), {})
    const planned = payload.names.map((n) => ({ name: n, src: joinFn(base, n), dst: joinFn(targetDir, n), isDir: !!sourceIsDir[n] }))
    const cls = classify(planned, existing)
    run = cls.clean
    skipped = cls.conflicts
    if (cls.conflicts.length) {
      // 决策 C：冲突中任一方为目录时禁用「覆盖全部」（只允许跳过/另存副本）；
      // 纯文件冲突保留覆盖。后端也会拒绝目录覆盖，这里先在 UI 层拦掉并说明原因。
      const hasDirConflict = cls.conflicts.some((t) => t.isDir || !!targetIsDir[t.name])
      const policy = await askConflict({ conflicts: cls.conflicts, total: planned.length, target: targetDir, hiddenSelected: 0, allowOverwrite: !hasDirConflict }, 0)
      if (policy === null) return
      if (pane === 'remote' && host.value !== h) return // 冲突确认期间切主机：作废
      const applied = applyPolicy(cls.conflicts, policy, existing)
      run = cls.clean.concat(applied.run)
      skipped = applied.skipped
    }
  } catch (e) {
    // 混合面板：本地分支保留裸 err(e)，远程分支归口复核（本地 IO 失败不是链路信号）
    if (pane === 'local') err(e)
    else await remoteOpFailed(e, h)
    return
  }
  for (const t of skipped) {
    pushTransfer(transfers.value, { direction: 'move', name: t.name, src: t.src, dst: t.dst, size: 0, status: '跳过', elapsed: 0 })
  }
  const done = []
  for (const t of run) {
    if (pane === 'remote' && host.value !== h) break // 批量移动中切主机：中止剩余项
    const rec = { direction: 'move', name: t.name, src: t.src, dst: t.dst, size: 0, status: '处理中', startedAt: Date.now() }
    pushTransfer(transfers.value, rec)
    try {
      if (pane === 'local') await RenameLocal(t.src, t.dst)
      else await SftpMove(h, '', t.src, t.dst)
      rec.status = '完成'
      done.push(t.sourceName || t.name)
    } catch (e) {
      rec.status = '失败'
      rec.reason = String((e && e.message) || e)
      // §8.4 第 11 项：移动循环的失败同样按面板分派（本地 = 本地面板 IO，远程 = 链路信号）
      if (pane === 'local') err(e)
      else await remoteOpFailed(e, h)
    }
    rec.elapsed = Math.floor((Date.now() - rec.startedAt) / 1000)
  }
  if (pane === 'local') await loadLocal()
  else if (host.value === h) await loadRemote()
  // spec §6.4：失败/跳过的项还留在原处，必须保持选中便于重试——只移除确实完成的项。
  if (pane === 'local' || host.value === h) sel.remove(pane === 'local' ? localSelection : remoteSelection, done)
}

// 系统拖入的落点回退记录：{pane, ts}，由 dragover（主要）与 drop 持续刷新。
// 它与坐标（屏幕像素 vs 页面坐标，实测不可靠）互为补充，见 dnd.pickDropPane；
// 生命周期只到「被 onFilesDropped 消费」或超过 TTL，不是视觉状态（视觉是 hoverPane）。
const lastDropPane = ref(null)
// 拖入期间悬停的面板：纯视觉高亮（spec R3 的「拖入期间高亮让用户确认」）。
const hoverPane = ref(null)
// 回退记录必须与视觉高亮分开：drop 一到就要清高亮（否则面板一直挂虚线框），
// 而 Wails 的 wails:file-drop 事件要经 Go 解析真实路径、几毫秒后才到 —— 那时只能靠这份记录。
function noteDropPane(pane) { lastDropPane.value = { pane, ts: Date.now() } }
function onPaneDragOver(pane) {
  if (hoverPane.value !== pane) hoverPane.value = pane
  noteDropPane(pane) // 持续刷新：外拖的 dragover 一定会经过这里
}
// ESC 取消的拖拽不会产生 drop：靠 window 的 dragend 兜底清高亮（dragleave 不用于此，
// 它会在面板子元素之间冒泡，频繁清会造成闪烁）。
function clearDropHover() { hoverPane.value = null }

// ===== 路径③：系统文件管理器拖入 =====
// webview 侧的 dragover/drop 监听由 App.vue 在启动时注册一次（Wails JS 版 OnFileDrop），
// 这里只把「落点判定 + 投递」注册为处理器：KeepAlive 下切走标签即摘除，
// 否则「端口转发/文件同步」标签下拖入文件也会投递到 SFTP 面板。
function onFilesDropped(payload) {
  if (!payload || !payload.paths || !payload.paths.length) return
  const localEl = document.querySelector('[data-pane="local"]')
  const remoteEl = document.querySelector('[data-pane="remote"]')
  if (!localEl || !remoteEl) return
  const rects = { local: localEl.getBoundingClientRect(), remote: remoteEl.getBoundingClientRect() }
  // 坐标单位 / DPI 缩放需实测（spec R3）：坐标命中优先，否则用刚才 DOM drop 命中的面板
  // （TTL 3s，防陈旧）；两者都没有才提示无效，绝不猜一个面板乱投。
  const pane = pickDropPane({ x: payload.x, y: payload.y }, rects, lastDropPane.value)
  lastDropPane.value = null
  hoverPane.value = null
  if (!pane) { err('落点无效：请把文件拖到左侧本地或右侧远程面板上再松手'); return }
  handleSystemDrop(pane, payload.paths).catch((e) => err(e))
}

async function handleSystemDrop(pane, paths) {
  // 发起时快照：StatPaths await 期间切主机/切目录不得改变本次落点。
  const h = host.value
  const remoteTarget = remotePath.value
  const localBase = localPath.value || '/'
  let infos
  try { infos = await StatPaths(paths) } catch (e) { err(e); return }
  // PathInfo.Err 带 omitempty：成功项的 JSON 里**没有** err 键，因此只能用 if (i.err) 判失败。
  for (const i of infos) if (i.err) err(i.path + '：' + i.err)
  const ok = infos.filter((i) => !i.err)
  if (!ok.length) return
  if (pane === 'remote') {
    if (!connected.value) { err('远程未连接，无法上传'); return }
    if (host.value !== h) { err('已切换主机，取消上传'); return }
    await runBatch({ direction: 'upload', names: ok.map((i) => i.name), sourceDir: '', targetDir: remoteTarget, sourceItems: visibleLocalItems.value, systemPaths: ok })
    return
  }
  const base = localBase
  const existing = (visibleLocalItems.value || []).map((it) => it.name)
  const conflicts = ok.filter((i) => existing.includes(i.name))
  let policy = 'skip'
  if (needsConfirm({ conflictCount: conflicts.length, hiddenSelected: 0 })) {
    const chosen = await askConflict({ conflicts: conflicts.map((i) => ({ name: i.name })), total: ok.length, target: base, hiddenSelected: 0 }, 0)
    if (chosen === null) return
    policy = chosen
  }
  for (const i of ok) {
    const hasConflict = existing.includes(i.name)
    if (hasConflict && policy === 'skip') {
      pushTransfer(transfers.value, { direction: 'copy', name: i.name, src: i.path, dst: localJoin(base, i.name), size: i.size, status: '跳过', elapsed: 0 })
      continue
    }
    let name = i.name
    if (hasConflict && policy === 'rename') {
      name = copyName(i.name, existing, !!i.isDir)
      existing.push(name) // 累积已占用的名字，否则两个同名源会算出同一个新名
    }
    const dst = localJoin(base, name)
    const rec = { direction: 'copy', name, src: i.path, dst, size: i.size, status: '处理中', startedAt: Date.now() }
    pushTransfer(transfers.value, rec)
    try { await CopyLocal(i.path, dst); rec.status = '完成' } catch (e) { rec.status = '失败'; rec.reason = String((e && e.message) || e); err(e) }
    rec.elapsed = Math.floor((Date.now() - rec.startedAt) / 1000)
  }
  await loadLocal()
}

onMounted(async () => {
  await loadHosts()
  syncConnection() // 首次进入即同步已连接状态（M23）
  // V2：locations.load() 失败不得中断后续恢复（与下面 sftpui.load 同款兜底）：ListLocations reject
  // 时裸 await 会让 sftpui.load / 本地恢复 / loadLocal 全不执行，本地面板直接空着、用户以为坏了。
  // 失败只记日志，继续往下走。书签与双侧最近位置（T6 store）供两个面板头的位置下拉使用。
  try { await locations.load() } catch (e) { err(e) }
  // presets.toml 坏掉时只发一次 startup 事件可能早于前端订阅而丢失，所以由这里补一次用户可见提示
  if (locations.presetsError) err('预设文件解析失败：' + locations.presetsError)
  // B3/B4 顺序是硬约束，且这里的 load() 失败必须被吞掉（审核 F8）：裸 await 会让下面
  // 恢复本地面板的两次调用全不执行（本地面板直接空着，用户以为坏了）。
  try { await sftpui.load() } catch (e) { err(e) }
  // 本地恢复（§6.4 B3）：记忆值优先，为空或打不开才回落到当前工作目录。
  // 探针必须用**会抛错**的 fetchLocal：loadLocal 内部吞错，判不出"这个目录打不开"（§6.5）。
  const rememberedLocal = sftpui.lastPathFor('local')
  let localTarget = ''
  if (rememberedLocal) {
    try { await fetchLocal(rememberedLocal); localTarget = rememberedLocal } catch (e) { localTarget = '' }
  }
  if (!localTarget) {
    let cwd = '/'
    try { cwd = await Cwd() } catch (e) { err(e); cwd = '/' }
    // 文案逐字取自 spec §10，级别必须是 warn（审核 F7：err() 硬编码 error，会误导验收 grep）
    if (rememberedLocal) warn('上次的本地目录 ' + rememberedLocal + ' 已不可用，已回到 ' + cwd)
    localTarget = cwd
  }
  localPath.value = localTarget
  await loadLocal()
  // 剪贴板能力查询必须放进**这个** onMounted：sftpRestoreWiring.test.js 用正则取第一个
  // onMounted 的两条顺序断言，新增第二个 onMounted 会让它们全红。不 await：不拖慢启动路径。
  ClipboardFileSupport().then((v) => { clipboardFileSupport.value = !!v }).catch(() => { clipboardFileSupport.value = false })
})

// KeepAlive 生命周期：切入时挂菜单监听、重启时钟并同步连接状态；切出时停时钟。
// 必须成对挂摘：SftpView 被 <KeepAlive> 缓存，setup 只跑一次（App.vue:57-61）。
// 在 setup 顶层注册会让「端口转发/文件同步」标签下按 Delete 弹出 SFTP 的删除确认框，
// 因此注册写进既有的 onActivated（那里已经在挂 click 监听）。
onActivated(() => {
  window.addEventListener('click', outsideClick)
  window.addEventListener('keydown', onKeydown)
  window.addEventListener('dragend', clearDropHover)
  setSystemDropHandler(onFilesDropped)
  // 进度订阅同样成对挂摘：切走标签后仍在的订阅会把帧落到已离开的视图上。
  offProgress = EventsOn(TRANSFER_PROGRESS_EVENT, onTransferProgress)
  startClock()
  syncConnection()
})
function teardownActiveListeners() {
  cancelPendingBottomTab()
  window.removeEventListener('click', outsideClick)
  window.removeEventListener('keydown', onKeydown)
  window.removeEventListener('dragend', clearDropHover)
  if (offProgress) { offProgress(); offProgress = null }
  stopClock()
}
onDeactivated(() => {
  teardownActiveListeners()
  setSystemDropHandler(null)
  onSplitterUp() // 拖拽中切标签：不摘会残留 window mousemove/mouseup
})
onUnmounted(() => {
  teardownActiveListeners()
  setSystemDropHandler(null)
  onSplitterUp()
})
</script>

<template>
  <div class="sftp">
    <div class="toolbar">
      <select v-model="host" @change="onHostChange">
        <option v-for="h in hosts" :key="h" :value="h">{{ h }}</option>
      </select>
      <button v-if="!connected" class="primary" @click="connect" :disabled="!host"><AppIcon name="plug" :size="13" /><span>连接</span></button>
      <button v-else @click="disconnect"><AppIcon name="unplug" :size="13" /><span>断开</span></button>
      <!-- 工具栏刷新刷两侧，本地半边未连接也能刷 ⇒ 这里**刻意不带 :disabled**（spec §5.1/§5.4） -->
      <button @click="refreshAll"><AppIcon name="refresh" :size="13" />刷新</button>
      <label class="hidden-toggle">
        <input type="checkbox" v-model="showAll" /> 显示隐藏文件
      </label>
    </div>
    <div class="panes">
      <!-- @dragenter.prevent 不是装饰：WebKitGTK 上只有 @dragover.prevent 时，面板级 drop 根本不会派发
           （Linux 真机实测：面板内行拖拽能成、跨面板拖拽完全无反应）；Chromium/WebView2 两者都行。 -->
      <div class="pane-wrap" data-pane="local" :class="{ 'drop-hover': hoverPane === 'local' }" @dragenter.prevent @dragover.prevent="onPaneDragOver('local')" @drop.prevent="onPaneDrop('local', { event: $event })">
        <FilePane title="本地" :path="localPath || '/'" :items="visibleLocalItems" :sel-keys="[...localSelection.keys]" :anchor="localSelection.anchor"
          :show-hidden="showAll" :loading="localLoading" :actions="actionsFor('local')" :hidden-selected="hiddenFor('local')"
          :presets="locations.presetsForPane('local', '')" :disks="locations.disksForPane('local')"
          :bookmarks="locations.bookmarksForPane('local', '')" :recents="locations.recentsForPane('local', '')" :bookmarked="bookmarkedFor('local')"
          :sort-key="sftpui.sort.local.key" :sort-dir="sftpui.sort.local.dir"
          @select="onSelect('local', $event)" @open="openLocal" @action="onPaneAction('local', $event)"
          @pick-position="pickPosition('local', $event)" @toggle-bookmark="toggleBookmark('local')" @search="search.pane = 'local'; search.visible = true"
          @clear="sel.clear(localSelection)"
          @navigate="onNavigate('local', $event)"
          @sort="onSort('local', $event)"
          @context="showMenu('local', $event)" @visible="localVisible = $event" @focus="focusedPane = 'local'"
          @dragstart="onDragStart('local', $event)" @dropon="onMoveDrop('local', $event)" />
      </div>
      <div class="pane-wrap" data-pane="remote" :class="{ 'drop-hover': hoverPane === 'remote' }" @dragenter.prevent @dragover.prevent="onPaneDragOver('remote')" @drop.prevent="onPaneDrop('remote', { event: $event })">
        <FilePane title="远程" :path="remotePath" :items="visibleRemoteItems" :sel-keys="[...remoteSelection.keys]" :anchor="remoteSelection.anchor"
          :empty-hint="!connected ? '未连接远程主机，请在左上角选择主机并点击「连接」' : ''"
          :show-hidden="showAll" :loading="remoteLoading" :actions="actionsFor('remote')" :hidden-selected="hiddenFor('remote')"
          :presets="locations.presetsForPane('remote', host)"
          :bookmarks="locations.bookmarksForPane('remote', host)" :recents="locations.recentsForPane('remote', host)" :bookmarked="bookmarkedFor('remote')"
          :sort-key="sftpui.sort.remote.key" :sort-dir="sftpui.sort.remote.dir"
          @select="onSelect('remote', $event)" @open="openRemote" @action="onPaneAction('remote', $event)"
          @pick-position="pickPosition('remote', $event)" @toggle-bookmark="toggleBookmark('remote')" @search="search.pane = 'remote'; search.visible = true"
          @clear="sel.clear(remoteSelection)"
          @navigate="onNavigate('remote', $event)"
          @sort="onSort('remote', $event)"
          @context="showMenu('remote', $event)" @visible="remoteVisible = $event" @focus="focusedPane = 'remote'"
          @dragstart="onDragStart('remote', $event)" @dropon="onMoveDrop('remote', $event)" />
      </div>
    </div>
    <div class="splitter" data-role="log-splitter" role="separator" aria-orientation="horizontal"
      tabindex="0" title="拖动调整底部面板高度" @mousedown="onSplitterDown" @keydown="onSplitterKey"></div>
    <div class="bottompane ui-panel" :style="{ height: logHeight + 'px' }">
      <div class="bottomtabs" role="tablist">
        <button role="tab" data-tab="transfer" :aria-selected="bottomTab === 'transfer'" :class="{ active: bottomTab === 'transfer' }" @click="selectBottomTab('transfer')">传输<template v-if="runningTransferCount">（{{ runningTransferCount }} 进行中）</template><template v-if="failedTransferCount"> · {{ failedTransferCount }} 失败</template></button>
        <button role="tab" data-tab="log" :aria-selected="bottomTab === 'log'" :class="{ active: bottomTab === 'log' }" @click="selectBottomTab('log')">日志</button>
      </div>
      <div class="bottombody">
        <div v-show="bottomTab === 'transfer'" class="tabbody"><TransferQueue :transfers="transfers" :now="now" @copy-failures="copyFailures"
          @cancel="cancelTransfer" @retry="retryItem" @resume="resumeItem" @clean="cleanItem" /></div>
        <div v-show="bottomTab === 'log'" class="tabbody"><LogPanel :source-types="['sftp', 'system']" scope="sftp" :active="bottomTab === 'log'" /></div>
      </div>
    </div>

    <!-- 菜单矩阵（spec §5.3）：只以 menuHasItem 一个判据切"空白/面板级"与"文件行"两支；
         每项的置灰统一写 `remoteDep && !connected` —— remoteDep 是 remoteDepFor(name) 经
         v-for 接进来的别名，保证模板里只有一种置灰表达式（模板内 ref 自动解包，不能写 .value）。 -->
    <ContextMenu :visible="menu.visible" :x="menu.x" :y="menu.y" @close="closeMenu">
      <template v-if="!menuHasItem">
        <!-- 空白/面板级（列头与过滤栏背景同此）：🔄 刷新 · 📁 新建文件夹 · ⬆ 上传文件… -->
        <template v-for="remoteDep in [remoteDepFor('refresh')]" :key="'blank-pane'">
          <button class="mi-normal" :disabled="remoteDep && !connected" @click="doAction('refresh')"><span class="ic">🔄</span>刷新</button>
          <button class="mi-normal" :disabled="remoteDep && !connected" @click="doAction('mkdir')"><span class="ic">📁</span>新建文件夹</button>
        </template>
        <template v-for="remoteDep in [remoteDepFor('upload-picked')]" :key="'blank-picked'">
          <button class="mi-transfer" :disabled="remoteDep && !connected" @click="doAction('upload-picked')"><span class="ic">⬆</span>上传文件…</button>
        </template>
      </template>
      <template v-else>
        <!-- 远程面板 · 文件行：⬇ 下载… · ⬆ 上传… · ✏ 重命名 · 🗑 删除 · ── · 🔄 刷新（不含 mkdir） -->
        <template v-if="menu.pane === 'remote'">
          <template v-for="remoteDep in [remoteDepFor('download')]" :key="'row-remote'">
            <button class="mi-transfer" :disabled="remoteDep && !connected" @click="doAction('download')"><span class="ic">⬇</span>下载…</button>
            <button class="mi-transfer" :disabled="remoteDep && !connected" @click="doAction('upload')"><span class="ic">⬆</span>上传…</button>
            <MenuSubmenu label="复制" :items="COPY_ITEMS" @pick="doAction($event)" />
            <button class="mi-edit" :disabled="remoteDep && !connected" @click="doAction('rename')"><span class="ic">✏</span>重命名</button>
            <button class="mi-danger" :disabled="remoteDep && !connected" @click="doAction('remove')"><span class="ic">🗑</span>删除</button>
            <button class="sep mi-normal" :disabled="remoteDep && !connected" @click="doAction('refresh')"><span class="ic">🔄</span>刷新</button>
          </template>
        </template>
        <!-- 本地面板 · 文件行：⬆ 上传到远程 · ✏ 重命名 · 🗑 删除 · ── · 🔄 刷新（不含 mkdir） -->
        <template v-else>
          <template v-for="remoteDep in [remoteDepFor('upload')]" :key="'row-local-remote'">
            <button class="mi-transfer" :disabled="remoteDep && !connected" @click="doAction('upload')"><span class="ic">⬆</span>上传到远程</button>
          </template>
          <MenuSubmenu label="复制" :items="COPY_ITEMS" @pick="doAction($event)" />
          <template v-for="remoteDep in [remoteDepFor('rename')]" :key="'row-local'">
            <button class="mi-edit" :disabled="remoteDep && !connected" @click="doAction('rename')"><span class="ic">✏</span>重命名</button>
            <button class="mi-danger" :disabled="remoteDep && !connected" @click="doAction('remove')"><span class="ic">🗑</span>删除</button>
            <button class="sep mi-normal" :disabled="remoteDep && !connected" @click="doAction('refresh')"><span class="ic">🔄</span>刷新</button>
          </template>
        </template>
      </template>
    </ContextMenu>

    <AppDialog
      :visible="dialog.visible"
      :mode="dialog.mode"
      :title="dialog.title"
      :message="dialog.message"
      :initial="dialog.initial"
      @ok="onDialogOk"
      @cancel="onDialogCancel"
    />

    <ConflictDialog :visible="conflict.visible" :target="conflict.plan && conflict.plan.target"
      :total="conflict.plan && conflict.plan.total" :conflicts="conflict.plan ? conflict.plan.conflicts.map((c) => c.name) : []"
      :hidden-selected="conflict.hiddenSelected"
      :allow-overwrite="conflict.plan ? conflict.plan.allowOverwrite !== false : true"
      @confirm="onConflictConfirm" @cancel="onConflictCancel" />

    <!-- 只挂一个实例，用 :scope 切换面板（组件内用全局 querySelector 聚焦，两个实例会打架） -->
    <!-- @failed：深搜是远程操作，失败必须进连接失效复核的同一个归口（spec §8.4 第 13 项） -->
    <SearchOverlay :visible="search.visible" :scope="search.pane" :host="host" :root="search.pane === 'local' ? localPath : remotePath"
      @close="search.visible = false" @open-hit="openHit" @failed="remoteOpFailed" />
  </div>
</template>

<style scoped>
.sftp { display: flex; flex-direction: column; height: 100%; gap: 8px; }
.toolbar { display: flex; gap: 8px; align-items: center; }
.panes { display: flex; gap: 8px; flex: 1; min-height: 0; }
/* 放置区容器：承接 .panes 的伸缩；data-pane 同时是系统拖入命中测试的锚点 */
.pane-wrap { flex: 1; display: flex; min-width: 0; }
/* 系统拖入悬停提示（spec R3 的「拖入期间高亮，让用户确认落点」）：落点回退靠它可见 */
.pane-wrap.drop-hover { outline: 2px dashed var(--accent); outline-offset: -2px; border-radius: 4px; }
.splitter { height: 7px; flex: none; cursor: row-resize; position: relative; background: transparent; border-top: 1px solid transparent; border-bottom: 1px solid transparent; transition: background 0.15s, border-color 0.15s; }
.splitter::after { content: ''; position: absolute; left: 50%; top: 50%; width: 36px; height: 3px; border-radius: 2px; background: var(--border-strong); transform: translate(-50%, -50%); opacity: 0.6; transition: background 0.15s, opacity 0.15s; }
.splitter:hover::after, .splitter:focus::after { background: var(--accent); opacity: 1; }
.bottompane { flex: none; display: flex; flex-direction: column; overflow: hidden; }
.bottomtabs { display: flex; gap: 4px; padding: 6px 8px 0; flex: none; border-bottom: 1px solid var(--border); background: var(--bg-elev); }
.bottomtabs button { height: auto; padding: 5px 12px; border: 1px solid transparent; border-bottom: none; border-radius: 6px 6px 0 0; background: transparent; color: var(--text-dim); font-size: var(--fs-12); margin-bottom: -1px; }
.bottomtabs button:hover:not(.active) { background: var(--surface); color: var(--text); }
.bottomtabs button.active { background: var(--surface); border-color: var(--border); border-bottom-color: var(--surface); color: var(--accent); font-weight: 600; }
.bottombody { flex: 1; min-height: 0; padding: 8px; }
.tabbody { height: 100%; }
.hidden-toggle { display: flex; align-items: center; gap: 4px; font-size: var(--fs-12); color: var(--text-dim); }
</style>
