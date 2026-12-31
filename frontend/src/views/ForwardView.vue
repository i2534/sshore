<script setup>
import { ref, computed, onMounted, onUnmounted, onActivated, onDeactivated } from 'vue'
import { ListTunnels, CreateTunnel, UpdateTunnel, DeleteTunnel, ImportCommand, TunnelStates } from '../../wailsjs/go/app/App'
import RuleCard from '../components/RuleCard.vue'
import LogPanel from '../components/LogPanel.vue'
import AppDialog from '../components/AppDialog.vue'
import AppIcon from '../components/AppIcon.vue'
import { useLogStore } from '../stores/logs'
import { useHostsStore } from '../stores/hosts'
import { useConfirmDialog } from '../composables/useConfirmDialog'
import { modeDesc } from '../utils/forward'

const tunnels = ref([])
const cmd = ref('')
const loadError = ref('')
const opError = ref('')
const logStore = useLogStore()
const hostsStore = useHostsStore()
const hosts = computed(() => hostsStore.hosts)
const states = ref({})

const { dialog, openConfirm, onDialogOk, onDialogCancel } = useConfirmDialog()

const showForm = ref(false)
const editingId = ref(null)
const formError = ref('')
const form = ref(newTunnel())

function newTunnel() {
  return {
    name: '',
    mode: 'local',
    host: '',
    listen_bind: '127.0.0.1',
    listen_port: 5432,
    // 目标主机必须有值:`-L 23080::3080`(空目标)会让 ssh 解析空主机名失败,
    // 表现为连接即 RST 而进程不退出 → 界面误报 connected。
    target_host: '127.0.0.1',
    target_port: 5432,
    proxy_jump: '',
    auto_reconnect: true,
  }
}

async function refresh() {
  try {
    tunnels.value = (await ListTunnels()) || []
    states.value = (await TunnelStates()) || {}
    loadError.value = ''
  } catch (e) { loadError.value = String(e) }
}
async function loadHosts() {
  try { await hostsStore.load() } catch (e) { loadError.value = String(e) }
}
async function doImport() {
  opError.value = ''
  try {
    await ImportCommand(cmd.value)
    cmd.value = ''
    await refresh()
  } catch (e) { opError.value = String(e) }
}
function openCreate() {
  editingId.value = null
  form.value = newTunnel()
  formError.value = ''
  showForm.value = true
}
function openEdit(t) {
  editingId.value = t.id
  form.value = { ...t }
  formError.value = ''
  showForm.value = true
}
function closeForm() {
  showForm.value = false
  formError.value = ''
}
async function submit() {
  if (!form.value.host) return
  formError.value = ''
  try {
    if (editingId.value) await UpdateTunnel(form.value)
    else await CreateTunnel(form.value)
    showForm.value = false
    editingId.value = null
    form.value = newTunnel()
    await refresh()
  } catch (e) { formError.value = String(e) }
}
async function remove(t) {
  const ok = await openConfirm('确认删除', `删除规则「${t.name || t.host}」？`)
  if (!ok) return
  opError.value = ''
  try {
    await DeleteTunnel(t.id)
    await refresh()
  } catch (e) { opError.value = String(e) }
}
onMounted(async () => { await loadHosts(); await refresh() })

// 状态转换经 'log' 事件流到达（source_type==='tunnel'）；App.vue 已持有全局订阅，
// 这里只订 pinia store，过滤后防抖刷新——不二次 EventsOn、不轮询。
// 本地 RuleCard 错误日志无 source_type（source_id==='rule'），被此过滤自然跳过。
let unsubLogs = null
let refreshTimer = null
onActivated(() => {
  if (unsubLogs) unsubLogs()
  unsubLogs = logStore.$subscribe((mutation, state) => {
    const logs = state.logs
    const last = logs[logs.length - 1]
    if (!last || last.source_type !== 'tunnel') return
    clearTimeout(refreshTimer)
    refreshTimer = setTimeout(refresh, 300)
  })
})
onDeactivated(() => {
  if (unsubLogs) { unsubLogs(); unsubLogs = null }
  clearTimeout(refreshTimer)
})
onUnmounted(() => {
  if (unsubLogs) { unsubLogs(); unsubLogs = null }
  clearTimeout(refreshTimer)
})
</script>

<template>
  <div class="fwd">
    <div class="panel ui-panel">
      <div class="toolbar">
        <button class="primary btn-ic" @click="openCreate"><AppIcon name="plus" :size="13" /> 新建规则</button>
        <button class="btn-ic" @click="refresh"><AppIcon name="refresh" :size="13" /> 刷新</button>
      </div>

      <RuleCard v-for="t in tunnels" :key="t.id" :tunnel="t" :state="states[t.id]" log-scope="forward"
        @edit="openEdit" @delete="remove" @changed="refresh" />
      <p v-if="loadError" class="empty err">加载失败: {{ loadError }}</p>
      <p v-if="opError" class="empty err">操作失败: {{ opError }}</p>
      <p v-else-if="!tunnels.length" class="empty">暂无规则，点「+ 新建规则」或导入 ssh 命令</p>

      <div class="import-box">
        <div class="import-label">快速导入 SSH 命令</div>
        <div class="import">
          <input v-model="cmd" placeholder="ssh -N -L 5432:127.0.0.1:5432 prod-db">
          <button @click="doImport">导入</button>
        </div>
      </div>
    </div>
    <div class="panel ui-panel"><LogPanel :tunnels="tunnels" :source-types="['tunnel', 'system']" scope="forward" /></div>

    <div v-if="showForm" class="ui-overlay" tabindex="-1" @keydown.stop>
      <div class="dialog" role="dialog" aria-modal="true" :aria-label="editingId ? '编辑转发规则' : '新建转发规则'">
        <div class="dhead">
          <span class="dtitle">{{ editingId ? '编辑转发规则' : '新建转发规则' }}</span>
          <button type="button" class="dclose" aria-label="关闭" @click="closeForm">×</button>
        </div>
        <form class="dform" @submit.prevent="submit">
          <div class="dbody">
            <div class="grid">
              <label class="field">
                <span>名称</span>
                <input v-model="form.name" placeholder="e.g. prod-db" />
              </label>
              <label class="field">
                <span>主机</span>
                <select v-model="form.host" required>
                  <option value="" disabled>选择主机</option>
                  <option v-if="form.host && !hosts.includes(form.host)" :value="form.host">{{ form.host }}</option>
                  <option v-for="h in hosts" :key="h" :value="h">{{ h }}</option>
                </select>
              </label>
              <label class="field span-2">
                <span>模式</span>
                <select v-model="form.mode">
                  <option value="local">本地转发 local (-L)</option>
                  <option value="remote">远程转发 remote (-R)</option>
                  <option value="dynamic">动态 SOCKS dynamic (-D)</option>
                </select>
              </label>
              <p v-if="form.mode" class="mode-hint span-2">{{ modeDesc(form.mode) }}</p>
              <label class="field">
                <span>监听地址</span>
                <input v-model="form.listen_bind" />
              </label>
              <label class="field">
                <span>监听端口</span>
                <input v-model.number="form.listen_port" type="number" />
              </label>
              <template v-if="form.mode !== 'dynamic'">
                <label class="field">
                  <span>目标主机</span>
                  <input v-model="form.target_host" placeholder="127.0.0.1" required />
                </label>
                <label class="field">
                  <span>目标端口</span>
                  <input v-model.number="form.target_port" type="number" required />
                </label>
              </template>
              <label class="field span-2">
                <span>跳板机</span>
                <input v-model="form.proxy_jump" placeholder="optional (ssh alias)" />
              </label>
              <label class="check span-2">
                <input v-model="form.auto_reconnect" type="checkbox" />
                <span>断线自动重连</span>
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

    <AppDialog
      :visible="dialog.visible"
      :mode="dialog.mode"
      :title="dialog.title"
      :message="dialog.message"
      @ok="onDialogOk"
      @cancel="onDialogCancel"
    />
  </div>
</template>

<style scoped>
.fwd { display: flex; height: 100%; gap: 12px; }
.panel { flex: 1; padding: 12px; overflow: auto; }
.toolbar { display: flex; gap: 8px; margin-bottom: 12px; }
.btn-ic { display: inline-flex; align-items: center; gap: 5px; }
.dialog {
  background: var(--bg-elev);
  border: 1px solid var(--border);
  border-radius: 8px;
  width: 520px;
  max-width: 92vw;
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
.check { display: inline-flex; align-items: center; gap: 6px; font-size: var(--fs-13); color: var(--text); cursor: pointer; }
.check input { width: auto; height: auto; margin: 0; padding: 0; background: none; border: none; cursor: pointer; }
.mode-hint { margin: -6px 0 0; color: var(--text-faint); font-size: var(--fs-12); line-height: 1.45; }
.form-err { margin: 12px 0 0; color: var(--danger); font-size: var(--fs-12); }
.import-box { margin-top: 14px; padding: 10px 12px; border: 1px solid var(--border); border-radius: 8px; background: var(--bg-elev); }
.import-label { font-size: var(--fs-11); color: var(--text-faint); margin-bottom: 6px; font-weight: 600; letter-spacing: 0.2px; }
.import { display: flex; gap: 6px; }
.import input { flex: 1; font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace; font-size: var(--fs-12); }
.empty { color: var(--text-faint); }
.empty.err { color: var(--danger); }
</style>
