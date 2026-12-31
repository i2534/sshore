<script setup>
import { ref, computed, onMounted, onUnmounted } from 'vue'
import { EventsOn, OnFileDrop, OnFileDropOff } from '../wailsjs/runtime/runtime'
import { dispatchSystemDrop } from './utils/systemDrop'
import { GetAppInfo, GetConfigStatus } from '../wailsjs/go/app/App'
import { useLogStore } from './stores/logs'
import { useSettingsStore } from './stores/settings'
import { useUpdateStore } from './stores/update'
import { stateLabel, statusMessage } from './utils/update'
import ForwardView from './views/ForwardView.vue'
import SftpView from './views/SftpView.vue'
import SyncView from './views/SyncView.vue'
import SettingsDialog from './components/SettingsDialog.vue'
import ConfigStatusBanner from './components/ConfigStatusBanner.vue'
import AppIcon from './components/AppIcon.vue'

const active = ref('forward')
const settingsVisible = ref(false)
const appVersion = ref('')
const logStore = useLogStore()
const settingsStore = useSettingsStore()
const updateStore = useUpdateStore()
const fatal = ref('')
// 配置只读/备份状态：启动后主动拉取（H5：损坏+备份失败时后端禁写，单靠启动 log 事件
// 可能早于前端订阅而丢失）。只读警告是持久横幅，不随 fatal 关闭按钮消失。
const configStatus = ref(null)

async function loadConfigStatus() {
  try {
    const st = await GetConfigStatus()
    configStatus.value = st || null
  } catch (e) {
    configStatus.value = null
    console.error('[sshore] config status load failed:', e)
  }
}

// 角标是否显示只由 store 派生值 badgeVisible 决定（available/ready）；
// 文案复用 utils/update.js，与设置页「更新」区共用同一来源，不另造状态字符串。
const badgeText = computed(() => statusMessage(updateStore.info))
const versionLabel = computed(() => stateLabel(updateStore.info))

function openSettings() {
  settingsVisible.value = true
  updateStore.acknowledge()
}

function onErr(evt) { fatal.value = evt.detail }
function dismissFatal() { fatal.value = '' }
let offLog = null
// 系统文件拖入：必须由前端调用 Wails 的 **JS 版** OnFileDrop 才会注册 webview 的
// dragover/dragleave/drop 监听（Go 版 runtime.OnFileDrop 只订阅 wails:file-drop 事件，
// 单用它收不到任何拖入）。挂载点放应用级：监听常驻，才不会有「切到别的标签后拖入文件
// 被 webview 直接导航走」的窗口；useDropTarget=false 表示不依赖 --wails-drop-target 样式，
// 由各视图自己按落点坐标判定目标面板。
// 注意：Linux/WebKitGTK 上 Wails 拿不到真实路径（CanResolveFilePaths=false），外部拖入
// 只有 Windows/WebView2 生效；监听仍在，至少保证 drop 被 preventDefault 不会导航。
onMounted(() => {
  OnFileDrop((x, y, paths) => dispatchSystemDrop({ x, y, paths }), false)
  // EventsOn 返回退订函数：不保存并在卸载时调用的话，dev 模式 HMR 重挂载会
  // 叠加注册，导致每条日志重复入 store（M6b）。
  offLog = EventsOn('log', (evt) => logStore.add(evt))
  window.addEventListener('sshore:error', onErr)
  // HTML 标题与 Wails 窗口标题保持一致：均为「SSHore <版本>」。index.html 里
  // 只留静态兜底 "SSHore"，版本需运行时从后端取；失败则保持兜底标题。
  GetAppInfo()
    .then((info) => {
      if (!info || !info.name) return
      appVersion.value = info.version || ''
      document.title = info.version ? `${info.name} ${info.version}` : info.name
    })
    .catch(() => {})
  loadConfigStatus()
  // 加载并应用用户设置（主题/字号/字体/启动自动连接）。失败不阻断界面，
  // 仅借全局错误通道提示，避免设置读取失败导致整个应用挂掉。
  settingsStore.load().catch((e) => {
    console.error('[sshore] settings load failed:', e)
    window.dispatchEvent(new CustomEvent('sshore:error', { detail: '设置加载失败: ' + String(e && e.message || e) }))
  })
  // 更新提示的启动接线必须在 App.vue：UpdateSection 位于 SettingsDialog 的 v-if 子树内，
  // 其 onMounted 只有打开设置才执行，不能依赖它取快照。先订阅再取快照（hydrate 内部即
  // ensureListening）；hydrate 失败只落 store.error，这里再 .catch 兜底，避免未处理 rejection。
  updateStore.ensureListening()
  updateStore.hydrate().catch((e) => {
    console.error('[sshore] update hydrate failed:', e)
  })
})
onUnmounted(() => {
  if (offLog) offLog()
  OnFileDropOff()
  // 退订走 store 保存的退订函数（stopListening），不直接 EventsOff 事件名：
  // 后者会清掉同名事件的全部监听器，第二个订阅者会被静默误退订。
  updateStore.stopListening()
  window.removeEventListener('sshore:error', onErr)
})
</script>

<template>
  <div class="app">
    <nav class="sidebar">
      <div class="brand">
        <span class="brand-name">SSHore</span>
        <span v-if="appVersion" class="brand-ver">{{ appVersion }}</span>
      </div>
      <div class="nav-group">
        <button :class="{ active: active === 'forward' }" @click="active = 'forward'">
          <AppIcon name="forward" :size="15" /><span>端口转发</span>
        </button>
        <button :class="{ active: active === 'sync' }" @click="active = 'sync'">
          <AppIcon name="sync" :size="15" /><span>文件同步</span>
        </button>
        <button :class="{ active: active === 'sftp' }" @click="active = 'sftp'">
          <AppIcon name="sftp" :size="15" /><span>SFTP</span>
        </button>
      </div>
      <button class="settings" :title="versionLabel" @click="openSettings">
        <AppIcon name="settings" :size="15" /><span>设置</span>
        <span v-if="updateStore.badgeVisible" class="badge" :aria-label="badgeText" :title="badgeText" />
      </button>
    </nav>
    <main class="workspace">
      <ConfigStatusBanner :status="configStatus" />
      <div v-if="fatal" class="fatal">⚠ 界面错误: {{ fatal }} <button class="fatal-close" @click="dismissFatal">×</button></div>
      <KeepAlive>
        <ForwardView v-if="active === 'forward'" key="forward" />
        <SftpView v-else-if="active === 'sftp'" key="sftp" />
        <SyncView v-else key="sync" />
      </KeepAlive>
    </main>
    <SettingsDialog :visible="settingsVisible" @close="settingsVisible = false" />
  </div>
</template>

<style>
.app { display: flex; height: 100vh; }
.sidebar { width: 156px; border-right: 1px solid var(--border); background: var(--bg-elev); padding: 10px 0 8px; flex-shrink: 0; display: flex; flex-direction: column; }
.brand { display: flex; align-items: center; gap: 6px; padding: 4px 14px 14px; }
.brand-name { font-weight: 700; font-size: var(--fs-14); color: var(--text); letter-spacing: 0.2px; }
.brand-ver { font-size: var(--fs-11); color: var(--text-faint); background: var(--surface); border: 1px solid var(--border); border-radius: 10px; padding: 0 6px; line-height: 1.5; }
.nav-group { display: flex; flex-direction: column; gap: 2px; padding: 0 8px; }
.sidebar button { display: flex; align-items: center; justify-content: flex-start; gap: 8px; width: 100%; height: auto; text-align: left; padding: 9px 12px; border: none; border-radius: 6px; background: none; cursor: pointer; color: var(--text-dim); font-size: var(--fs-13); }
.sidebar button:hover:not(:disabled) { background: var(--surface); color: var(--text); }
.sidebar button.active { background: var(--accent-soft); color: var(--accent); font-weight: 600; }
.sidebar button.settings { position: relative; margin: auto 8px 0; width: auto; border-top: 1px solid var(--border); border-radius: 6px; padding-top: 10px; }
.sidebar .badge { position: absolute; top: 9px; right: 10px; width: 7px; height: 7px; border-radius: 50%; background: var(--accent); box-shadow: 0 0 0 2px var(--bg-elev); }
.workspace { flex: 1; padding: 12px; overflow: auto; text-align: left; }
.fatal { background: var(--danger); color: var(--on-danger); padding: 8px 12px; border-radius: 6px; margin-bottom: 12px; display: flex; align-items: center; justify-content: space-between; gap: 8px; }
.fatal-close { background: transparent; border: none; color: var(--on-danger); font-size: var(--fs-16); cursor: pointer; line-height: 1; padding: 0 4px; height: auto; }
</style>
