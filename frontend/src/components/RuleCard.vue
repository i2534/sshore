<script setup>
import { ref, computed } from 'vue'
import { StartTunnel, StopTunnel } from '../../wailsjs/go/app/App'
import { useLogStore } from '../stores/logs'
import { modeLabel } from '../utils/forward'
import AppIcon from './AppIcon.vue'

const props = defineProps({
  tunnel: { type: Object, required: true },
  state: { type: String, default: 'stopped' },
  // 日志过滤作用域（与 LogPanel 的 scope 对应）；缺省 '' 走 store 的 legacy 字段。
  logScope: { type: String, default: '' },
})
const emit = defineEmits(['edit', 'delete', 'changed'])
const busy = ref(false)
const logStore = useLogStore()

const dotCls = computed(() =>
  props.state === 'connected' ? 'on'
  : props.state === 'reconnecting' ? 'warn'
  : props.state === 'error' ? 'err' : 'off')

function toggleLog() {
  logStore.toggleFilterSource(props.logScope, props.tunnel.id)
}
const logOn = computed(() => logStore.sourceFor(props.logScope) === props.tunnel.id)

const stateText = computed(() =>
  props.state === 'connected' ? '已连接'
  : props.state === 'connecting' ? '连接中'
  : props.state === 'reconnecting' ? '重连中'
  : props.state === 'error' ? '错误' : '已停止')

const mappingText = computed(() => {
  const listen = `${props.tunnel.listen_bind}:${props.tunnel.listen_port}`
  if (props.tunnel.mode === 'dynamic') return `${listen} · ${props.tunnel.host}`
  const target = `${props.tunnel.target_host}:${props.tunnel.target_port}`
  return `${listen} → ${target} · ${props.tunnel.host}`
})

async function toggle() {
  busy.value = true
  try {
    if (props.tunnel.enabled) await StopTunnel(props.tunnel.id)
    else await StartTunnel(props.tunnel.id)
  } catch (e) {
    // 启停失败不再冒泡到全局 fatal 横幅：写入日志面板（转发视图可见），
    // 并照常刷新列表以同步后端真实状态。
    // V3（同 SyncCard S7）：source_id 必须是规则 id —— 「日志」按钮按 tunnel.id 过滤，
    // 写成恒定的 'rule' 会让恰好这些错误被 LogPanel 精确匹配过滤掉、永远看不见。
    logStore.add({
      source_id: props.tunnel.id,
      source_type: 'tunnel',
      level: 'error',
      message: `${props.tunnel.name || props.tunnel.host}: ${String(e)}`,
      ts: new Date().toISOString(),
    })
  } finally {
    emit('changed')
    busy.value = false
  }
}
</script>

<template>
  <div class="rule">
    <div class="head">
      <span :class="['dot', dotCls]"></span>
      <span class="name">{{ tunnel.name || tunnel.host }}</span>
      <span class="mode-badge">{{ modeLabel(tunnel.mode) }}</span>
      <span :class="['state-pill', dotCls]">{{ stateText }}</span>
      <button :class="['toggle-btn', { primary: !tunnel.enabled }]" :disabled="busy" @click="toggle">
        <AppIcon :name="tunnel.enabled ? 'stop' : 'play'" :size="12" />
        {{ tunnel.enabled ? '停止' : '启动' }}
      </button>
    </div>
    <div class="foot">
      <span class="meta" :title="mappingText">{{ mappingText }}</span>
      <div class="actions">
        <button class="ghost act-btn" @click="emit('edit', tunnel)"><AppIcon name="edit" :size="12" />编辑</button>
        <button class="ghost act-btn" :class="{ on: logOn }" @click="toggleLog"><AppIcon name="terminal" :size="12" />日志</button>
        <button class="ghost danger act-btn" @click="emit('delete', tunnel)"><AppIcon name="trash" :size="12" />删除</button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.rule { border: 1px solid var(--border); border-radius: 8px; padding: 10px 12px; margin-bottom: 8px; background: var(--bg-elev); transition: border-color 0.15s; }
.rule:hover { border-color: var(--border-strong); }
.head { display: flex; align-items: center; gap: 8px; }
.dot { width: 8px; height: 8px; border-radius: 50%; flex-shrink: 0; }
.dot.on { background: var(--success); }
.dot.off { background: var(--text-faint); }
.dot.warn { background: var(--warning); }
.dot.err { background: var(--danger); }
.name { font-weight: 600; font-size: var(--fs-13); color: var(--text); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.mode-badge { font-size: var(--fs-11); padding: 1px 6px; border-radius: 4px; background: var(--surface); border: 1px solid var(--border); color: var(--text-dim); white-space: nowrap; }
.state-pill { margin-left: auto; font-size: var(--fs-11); color: var(--text-faint); white-space: nowrap; }
.state-pill.on { color: var(--success); }
.state-pill.warn { color: var(--warning); }
.state-pill.err { color: var(--danger); }
.toggle-btn { height: calc(24px * var(--ui-scale)); font-size: var(--fs-12); padding: 0 10px; white-space: nowrap; flex-shrink: 0; }
.foot { display: flex; align-items: center; gap: 8px; margin-top: 8px; padding-top: 6px; border-top: 1px solid var(--surface); }
.meta { color: var(--text-dim); font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace; font-size: var(--fs-12); flex: 1 1 auto; min-width: 0; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.actions { display: flex; gap: 4px; flex-shrink: 0; align-items: center; }
.act-btn { height: calc(22px * var(--ui-scale)); font-size: var(--fs-11); padding: 0 7px; white-space: nowrap; }
button.ghost.on { color: var(--accent); border-color: var(--accent); background: var(--accent-soft); }
</style>
