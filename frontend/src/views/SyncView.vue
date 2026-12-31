<script setup>
import { ref, computed, onActivated, onDeactivated, onUnmounted } from 'vue'
import {
  ListSyncRules, CreateSyncRule, UpdateSyncRule, DeleteSyncRule,
  SyncRuleStates, SyncRuleStats, SyncRuleConflicts, ResolveSyncConflict,
  ConfirmSyncRuleDeletes, PickLocalDir,
} from '../../wailsjs/go/app/App'
import SyncCard from '../components/SyncCard.vue'
import SyncConflictsDialog from '../components/SyncConflictsDialog.vue'
import LogPanel from '../components/LogPanel.vue'
import AppDialog from '../components/AppDialog.vue'
import AppIcon from '../components/AppIcon.vue'
import { useLogStore } from '../stores/logs'
import { useSettingsStore } from '../stores/settings'
import { useHostsStore } from '../stores/hosts'
import { useConfirmDialog } from '../composables/useConfirmDialog'
import {
  newSyncRuleForm, syncRuleToForm, formToSyncRule, validateSyncRuleForm,
  statsOf, ruleLabel,
  canMirrorDelete, mirrorDeleteHint, shouldRefresh,
  dialogErrorText, shouldSubscribe,
} from '../utils/sync'

// 只有同步与系统日志进这个视图：sftp 传输日志的 source_id 是 host 而不是规则 id，
// 加进来既污染隔离、又永远命中不了按规则过滤（spec §9.4）。
const SOURCE_TYPES = ['sync', 'system']

const rules = ref([])
const states = ref({})
const stats = ref({})
const loadError = ref('')
const opError = ref('')
const logStore = useLogStore()
const settingsStore = useSettingsStore()
const hostsStore = useHostsStore()
const hosts = computed(() => hostsStore.hosts)

const { dialog, openConfirm, onDialogOk, onDialogCancel } = useConfirmDialog()

const showForm = ref(false)
const editingId = ref(null)
const formError = ref('')
const form = ref(newSyncRuleForm())

const conflictsVisible = ref(false)
const conflictsFor = ref({ id: '', name: '' })
const conflicts = ref([])
// V5：冲突列表请求序号（同 SftpView remoteSeq/localSeq 写法）。每次 openConflicts 自增，
// 过期响应直接丢弃 —— 否则 A 的响应晚于 B 返回时会覆盖 B 的列表，而标题仍是 B，裁决发到错误规则。
let conflictsSeq = 0
// 裁决后的冲突重取也带序号：单条/批量在飞时用户可能已关闭对话框或切到别的规则，
// 旧重取的迟到响应不得覆盖新规则列表。
let refetchSeq = 0
// FIX 1：裁决失败的原因必须显示在对话框内部（左侧 opError 被遮罩挡住），
// 且批量在途时要防重复触发。
const conflictsError = ref('')
const resolveBusy = ref(false)

async function refresh() {
  try {
    rules.value = (await ListSyncRules()) || []
    states.value = (await SyncRuleStates()) || {}
    stats.value = (await SyncRuleStats()) || {}
    loadError.value = ''
  } catch (e) { loadError.value = String(e) }
}

async function loadHosts() {
  try { await hostsStore.load() } catch (e) { loadError.value = String(e) }
}

function openCreate() {
  editingId.value = null
  form.value = newSyncRuleForm()
  // S3：auto_reconnect 的纯函数兜底是 true，真正的默认取全局设置
  // （后端 App.AutoReconnectDefault，经 settings store 暴露）。
  form.value.auto_reconnect = settingsStore.autoReconnectDefault
  formError.value = ''
  showForm.value = true
}

function openEdit(rule) {
  editingId.value = rule.id
  form.value = syncRuleToForm(rule)
  formError.value = ''
  showForm.value = true
}

function closeForm() {
  showForm.value = false
  formError.value = ''
}

async function submit() {
  const msg = validateSyncRuleForm(form.value)
  if (msg) { formError.value = msg; return }
  formError.value = ''
  try {
    const payload = formToSyncRule(form.value)
    if (editingId.value) await UpdateSyncRule(payload)
    else await CreateSyncRule(payload)
    showForm.value = false
    editingId.value = null
    form.value = newSyncRuleForm()
    await refresh()
  } catch (e) { formError.value = String(e) }
}

async function pickLocalDir() {
  try {
    const dir = await PickLocalDir()
    if (dir) form.value.local_path = dir
  } catch (e) { formError.value = String(e) }
}

async function remove(rule) {
  const ok = await openConfirm('确认删除', '删除文件同步规则「' + ruleLabel(rule) + '」？这会同时清理它的状态文件与本地临时残留。')
  if (!ok) return
  opError.value = ''
  try {
    await DeleteSyncRule(rule.id)
    await refresh()
  } catch (e) { opError.value = String(e) }
}

function toggleLog(rule) {
  logStore.toggleFilterSource('sync', rule.id)
}

async function openConflicts(rule) {
  opError.value = ''
  conflictsError.value = '' // FIX 1b：打开对话框时清空上一次的错误
  const seq = ++conflictsSeq // V5：本次请求序号，await 期间若又打开别的规则则作废
  refetchSeq++ // 作废任何在途的旧重取
  try {
    conflictsFor.value = { id: rule.id, name: ruleLabel(rule) } // S6：与卡片同一回退顺序
    const list = (await SyncRuleConflicts(rule.id)) || []
    if (seq !== conflictsSeq) return // 过期响应丢弃：期间已打开更新的规则，不得覆盖其列表/标题
    conflicts.value = list
    conflictsVisible.value = true
  } catch (e) { if (seq === conflictsSeq) opError.value = String(e) }
}

// FIX 1c：无论裁决成功还是抛错（例如并发对账已把该路径解掉），末尾都要重取冲突列表，
// 否则对话框会一直展示已解决的陈旧行，用户再点只会继续失败。
async function refetchConflicts(ruleId = conflictsFor.value.id) {
  if (!ruleId) return
  const seq = ++refetchSeq
  try {
    const list = (await SyncRuleConflicts(ruleId)) || []
    if (seq !== refetchSeq) return // 已有更新的重取
    if (conflictsFor.value.id !== ruleId) return // 已切到别的规则
    conflicts.value = list
  } catch (e) {
    if (seq !== refetchSeq) return
    if (conflictsFor.value.id === ruleId) conflictsError.value = dialogErrorText(e)
  }
}

async function resolveOne({ rel, action }) {
  if (resolveBusy.value) return // 单条裁决同样 busy 防并发：一次只允许一条在飞
  const ruleId = conflictsFor.value.id
  resolveBusy.value = true
  conflictsError.value = '' // FIX 1b：每个裁决动作开始前清空错误
  try {
    await ResolveSyncConflict(ruleId, rel, action)
    await refresh()
  } catch (e) {
    if (conflictsFor.value.id === ruleId) conflictsError.value = dialogErrorText(e)
  } finally {
    if (conflictsFor.value.id === ruleId) await refetchConflicts(ruleId)
    resolveBusy.value = false
  }
}

async function resolveAll(action) {
  if (resolveBusy.value) return // FIX 1d：批量在途时拒绝再次触发
  // 捕获 ruleId 与路径快照：循环里 await 期间用户可能关闭对话框或切到别的规则，
  // 不能动态读 conflictsFor.value.id / conflicts.value，否则旧路径会打到新规则。
  const ruleId = conflictsFor.value.id
  const paths = conflicts.value.map((c) => c.rel_path)
  resolveBusy.value = true
  conflictsError.value = ''
  try {
    for (const rel of paths) {
      if (!conflictsVisible.value || conflictsFor.value.id !== ruleId) break
      await ResolveSyncConflict(ruleId, rel, action)
    }
    await refresh()
  } catch (e) {
    if (conflictsFor.value.id === ruleId) conflictsError.value = dialogErrorText(e)
  } finally {
    if (conflictsFor.value.id === ruleId) await refetchConflicts(ruleId)
    resolveBusy.value = false
  }
}

async function confirmDeletes({ rule, fingerprint, count }) {
  const ok = await openConfirm('确认删除本地文件', '将按远端状态删除 ' + count + ' 个本地文件，此操作不可撤销。确认继续？')
  if (!ok) return
  opError.value = ''
  try {
    await ConfirmSyncRuleDeletes(rule.id, fingerprint)
    await refresh()
  } catch (e) { opError.value = String(e) }
}

// 状态转换经 'log' 事件流到达；App.vue 已持有全局订阅，这里只订 pinia store
// 后防抖刷新 —— 不二次 EventsOn、不轮询（spec §9.3）。
let unsubLogs = null
let refreshTimer = null
// FIX 3：loadHosts()/refresh() 的 await 期间视图可能被 KeepAlive 切走。active 由
// onActivated/onDeactivated 维护，subscribe() 只在激活且未订阅时注册，避免在已隐藏
// 的实例上挂订阅与 300ms 定时器（切走本身会 unsubscribe，只有 unmount 中途才会永久泄漏）。
let active = false
function subscribe() {
  if (!shouldSubscribe(active, !!unsubLogs)) return
  unsubLogs = logStore.$subscribe((mutation, state) => {
    const logs = state.logs
    const last = logs[logs.length - 1]
    if (!last || !shouldRefresh(last.source_type, SOURCE_TYPES)) return
    clearTimeout(refreshTimer)
    refreshTimer = setTimeout(refresh, 300)
  })
  refreshTimer = setTimeout(refresh, 300)
}
function unsubscribe() {
  if (unsubLogs) { unsubLogs(); unsubLogs = null }
  clearTimeout(refreshTimer)
  refreshTimer = null
}

// App.vue 用 <KeepAlive>：切走不会触发 onUnmounted，所以必须用
// onActivated/onDeactivated 管理订阅与定时器（先例 SftpView.vue）。
onActivated(async () => {
  active = true
  if (!hosts.value.length) await loadHosts()
  await refresh()
  subscribe() // 若 await 期间已 onDeactivated，这里会因 active=false 而跳过
})
onDeactivated(() => { active = false; unsubscribe() })
onUnmounted(() => { active = false; unsubscribe() })
</script>

<template>
  <div class="sync">
    <div class="panel ui-panel">
      <div class="toolbar">
        <button class="primary btn-ic" @click="openCreate"><AppIcon name="plus" :size="13" /> 新建规则</button>
        <button class="btn-ic" @click="refresh"><AppIcon name="refresh" :size="13" /> 刷新</button>
      </div>

      <SyncCard v-for="r in rules" :key="r.id" :rule="r" :state="states[r.id]" :stats="statsOf(stats, r.id)"
        log-scope="sync" @edit="openEdit" @remove="remove" @log="toggleLog" @conflicts="openConflicts"
        @confirmDeletes="confirmDeletes" @changed="refresh" />

      <p v-if="loadError" class="empty err">加载失败: {{ loadError }}</p>
      <p v-if="opError" class="empty err">{{ opError }}</p>
      <p v-else-if="!rules.length" class="empty">暂无文件同步规则，点「+ 新建规则」</p>
    </div>

    <div class="panel ui-panel">
      <!-- S9：把规则传给 LogPanel，它的逐步 chips 才能显示规则名而不是 32 位 id；
           LogPanel 内部用 name || host 作 chip 文案。 -->
      <LogPanel :rules="rules" :source-types="SOURCE_TYPES" scope="sync" />
    </div>

    <div v-if="showForm" class="ui-overlay" tabindex="-1" @keydown.stop>
      <div class="dialog" role="dialog" aria-modal="true" :aria-label="editingId ? '编辑同步规则' : '新建同步规则'">
        <div class="dhead">
          <span class="dtitle">{{ editingId ? '编辑同步规则' : '新建同步规则' }}</span>
          <button type="button" class="dclose" aria-label="关闭" @click="closeForm">×</button>
        </div>
        <form class="dform" @submit.prevent="submit">
          <div class="dbody">
            <div class="grid">
              <label class="field">
                <span>名称</span>
                <input v-model="form.name" placeholder="e.g. prod-conf" />
              </label>
              <label class="field">
                <span>主机</span>
                <select v-model="form.host" required>
                  <option value="" disabled>选择主机</option>
                  <option v-if="form.host && !hosts.includes(form.host)" :value="form.host">{{ form.host }}</option>
                  <option v-for="h in hosts" :key="h" :value="h">{{ h }}</option>
                </select>
              </label>
              <label class="field">
                <span>SSH 用户</span>
                <input v-model="form.user" placeholder="留空用 ssh 配置默认" />
              </label>
              <label class="field">
                <span>类型</span>
                <select v-model="form.kind">
                  <option value="dir">目录</option>
                  <option value="file">单文件</option>
                </select>
              </label>
              <label class="field span-2">
                <span>远端路径</span>
                <input v-model="form.remote_path" placeholder="/srv/conf 或 ~/conf" required />
              </label>
              <div class="field span-2">
                <span>本地路径</span>
                <div class="input-btn">
                  <input v-model="form.local_path" placeholder="本地目录" required />
                  <button type="button" @click="pickLocalDir">选择目录</button>
                </div>
              </div>
              <label class="field">
                <span>递归深度</span>
                <input v-model.number="form.max_depth" type="number" />
              </label>
              <label class="field">
                <span>轮询间隔（秒）</span>
                <input v-model.number="form.poll_interval_s" type="number" min="1" max="3600" />
              </label>
              <div class="checks span-2">
                <label class="check"><input v-model="form.force_poll" type="checkbox" /> <span>强制轮询</span></label>
                <label class="check"><input v-model="form.auto_reconnect" type="checkbox" /> <span>断线自动重连</span></label>
                <!-- S4：编辑模式下后端 UpdateSyncRule 强制 Enabled=false，勾选毫无意义；
                     只在创建时渲染，编辑时改为说明运行状态由开始/停止按钮控制。 -->
                <label v-if="!editingId" class="check"><input v-model="form.enabled" type="checkbox" /> <span>启用</span></label>
                <span v-else class="hint">运行状态由卡片上的开始/停止按钮控制</span>
              </div>
              <div class="mirror-row span-2">
                <label class="check">
                  <input v-model="form.mirror_delete" type="checkbox" :disabled="!canMirrorDelete(form.kind)" />
                  <span>镜像删除（远端删除时同步删除本地）</span>
                </label>
                <span v-if="mirrorDeleteHint(form.kind)" class="hint">{{ mirrorDeleteHint(form.kind) }}</span>
              </div>
              <label class="field span-2">
                <span>排除项（每行一条，支持 .git/ 或 *.swp）</span>
                <textarea v-model="form.excludesText" rows="3" placeholder=".git/"></textarea>
                <span class="hint">已预填后端默认排除项（.git/、node_modules/、*.swp、*~、.DS_Store，镜像 internal/config/store.go:83-85）。清空文本框表示不排除任何路径，请谨慎。</span>
              </label>
            </div>
            <p v-if="formError" class="form-err">{{ formError }}</p>
          </div>
          <div class="dbtns">
            <button type="button" @click="closeForm">取消</button>
            <button type="submit" class="primary">{{ editingId ? '保存' : '创建' }}</button>
          </div>
        </form>
      </div>
    </div>

    <SyncConflictsDialog :visible="conflictsVisible" :conflicts="conflicts"
      :rule-name="conflictsFor.name" :error-text="conflictsError" :busy="resolveBusy"
      @close="conflictsVisible = false"
      @resolve="resolveOne" @resolveAll="resolveAll" />

    <AppDialog :visible="dialog.visible" mode="confirm" :title="dialog.title" :message="dialog.message"
      @ok="onDialogOk" @cancel="onDialogCancel" />
  </div>
</template>

<style scoped>
.sync { display: flex; height: 100%; gap: 12px; }
.panel { flex: 1; padding: 12px; overflow: auto; }
.toolbar { display: flex; gap: 8px; margin-bottom: 12px; }
.btn-ic { display: inline-flex; align-items: center; gap: 5px; }
.dialog {
  background: var(--bg-elev);
  border: 1px solid var(--border);
  border-radius: 8px;
  width: 580px;
  max-width: 94vw;
  max-height: 88vh;
  text-align: left;
  display: flex;
  flex-direction: column;
  overflow: hidden;
  box-shadow: 0 8px 32px rgba(0, 0, 0, 0.5);
}
.dhead { display: flex; align-items: center; justify-content: space-between; padding: 14px 20px 10px; border-bottom: 1px solid var(--border); flex: 0 0 auto; }
.dtitle { font-weight: 600; color: var(--text); }
.dclose { background: none; border: none; color: var(--text-dim); font-size: var(--fs-20); line-height: 1; cursor: pointer; padding: 2px 8px; border-radius: 4px; height: auto; }
.dclose:hover { background: var(--surface-hover); color: var(--text); }
.dform { display: flex; flex-direction: column; flex: 1 1 auto; min-height: 0; }
.dbody { flex: 1 1 auto; overflow-y: auto; padding: 16px 20px; }
.dbtns { display: flex; justify-content: flex-end; gap: 8px; padding: 10px 20px 14px; border-top: 1px solid var(--border); flex: 0 0 auto; }
.grid { display: grid; grid-template-columns: 1fr 1fr; gap: 12px; }
.span-2 { grid-column: 1 / -1; }
.field { display: flex; flex-direction: column; gap: 5px; font-size: var(--fs-12); color: var(--text-dim); }
.field input, .field select { width: 100%; background-color: var(--surface); }
.field textarea {
  box-sizing: border-box;
  width: 100%;
  background: var(--surface);
  color: var(--text);
  border: 1px solid var(--border);
  border-radius: 6px;
  padding: 6px 10px;
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  font-size: var(--fs-12);
  line-height: 1.5;
  resize: vertical;
}
.field textarea:focus { outline: none; border-color: var(--accent); }
.field textarea::placeholder { color: var(--text-faint); }
.input-btn { display: flex; gap: 8px; align-items: center; }
.input-btn input { flex: 1; min-width: 0; }
.input-btn button { flex: 0 0 auto; white-space: nowrap; }
.checks { display: flex; flex-wrap: wrap; align-items: center; gap: 10px 16px; }
.mirror-row { display: flex; flex-direction: column; gap: 4px; }
.check { display: inline-flex; align-items: center; gap: 6px; font-size: var(--fs-13); color: var(--text); cursor: pointer; }
.check input { width: auto; height: auto; margin: 0; padding: 0; background: none; border: none; cursor: pointer; }
.hint { color: var(--text-faint); font-size: var(--fs-12); line-height: 1.45; }
.form-err { margin: 12px 0 0; color: var(--danger); font-size: var(--fs-12); }
.empty { color: var(--text-faint); }
.empty.err { color: var(--danger); }
</style>
