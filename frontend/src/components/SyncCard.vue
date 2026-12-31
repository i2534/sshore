<script setup>
import { ref, computed } from 'vue'
import { StartSyncRule, StopSyncRule, RetrySyncRuleFailures } from '../../wailsjs/go/app/App'
import { useLogStore } from '../stores/logs'
import AppIcon from './AppIcon.vue'
import {
  stateLabel, dotClass, probeBadge, countsOf, alignText, currentFileName,
  deleteSummary, retryable, kindLabel, ruleLabel,
} from '../utils/sync'

const props = defineProps({
  rule: { type: Object, required: true },
  state: { type: String, default: 'stopped' },
  stats: { type: Object, default: () => ({}) },
  // 日志过滤作用域（与 LogPanel 的 scope 对应）；缺省 '' 走 store 的 legacy 字段。
  logScope: { type: String, default: '' },
})
const emit = defineEmits(['edit', 'remove', 'log', 'conflicts', 'confirmDeletes', 'changed'])

const busy = ref(false)
const logStore = useLogStore()

const dot = computed(() => dotClass(props.state))
const badge = computed(() => probeBadge(props.stats))
const counts = computed(() => countsOf(props.stats))
const align = computed(() => alignText(props.stats))
const current = computed(() => currentFileName(props.stats))
const pending = computed(() => deleteSummary(props.stats))
const canRetry = computed(() => retryable(props.stats))
const sourceMissing = computed(() => !!props.stats.SourceMissing)
const conflicts = computed(() => Number(props.stats.Conflicts) || 0)
const logOn = computed(() => logStore.sourceFor(props.logScope) === props.rule.id)

// 启停失败写入日志面板（同步视图可见）而不是冒泡成全局 fatal，并照常刷新。
// S7：source_id 必须是规则 id —— 卡片的「日志」按钮按规则 id 过滤；写成恒定的
// 'rule' 会让恰好这些错误被过滤掉、永远看不见。
function report(msg) {
  logStore.add({
    source_id: props.rule.id,
    source_type: 'sync',
    level: 'error',
    message: ruleLabel(props.rule) + ': ' + msg,
    ts: new Date().toISOString(),
  })
}

async function toggle() {
  busy.value = true
  try {
    if (props.rule.enabled) await StopSyncRule(props.rule.id)
    else await StartSyncRule(props.rule.id)
  } catch (e) {
    report(String(e))
  } finally {
    emit('changed')
    busy.value = false
  }
}

async function retry() {
  busy.value = true
  try {
    await RetrySyncRuleFailures(props.rule.id)
  } catch (e) {
    report(String(e))
  } finally {
    emit('changed')
    busy.value = false
  }
}
</script>

<template>
  <div class="card">
    <div class="head">
      <span :class="['dot', dot]"></span>
      <span class="name">{{ ruleLabel(rule) }}</span>
      <span :class="['badge', badge.level]" :title="badge.title">{{ badge.text }}</span>
      <span v-if="sourceMissing" class="badge err" title="远端根目录不可见，已暂停删除直到对账确认">源缺失</span>
      <span :class="['state', dot]">{{ stateLabel(state) }}</span>
      <button :class="['toggle-btn', { primary: !rule.enabled }]" :disabled="busy" @click="toggle">
        <AppIcon :name="rule.enabled ? 'stop' : 'play'" :size="12" />
        {{ rule.enabled ? '停止' : '启动' }}
      </button>
    </div>

    <div class="path-line" :title="`${rule.host}:${rule.remote_path} → ${rule.local_path}`">
      {{ kindLabel(rule.kind) }} · {{ rule.host }}:{{ rule.remote_path }} → {{ rule.local_path }}
    </div>

    <div class="counts">
      <span v-for="c in counts" :key="c.key" :class="['metric', { warn: c.key === 'conflicts' && c.value > 0, err: c.key === 'failed' && c.value > 0 }]">
        {{ c.label }} <b>{{ c.value }}</b>
      </span>
      <span v-if="align" class="align">{{ align }}</span>
      <span v-if="current" class="current" :title="current">· {{ current }}</span>
    </div>

    <div class="actions">
      <button v-if="conflicts > 0" class="ghost warn-btn act-btn" @click="emit('conflicts', rule)">冲突 {{ conflicts }}</button>
      <button v-if="pending" class="ghost warn-btn act-btn"
        @click="emit('confirmDeletes', { rule, fingerprint: pending.fingerprint, count: pending.count })">
        确认删除 {{ pending.count }}
      </button>
      <button v-if="canRetry" class="ghost act-btn" :disabled="busy" @click="retry">重试失败</button>
      <div class="actions-right">
        <button class="ghost act-btn" @click="emit('edit', rule)"><AppIcon name="edit" :size="12" />编辑</button>
        <button class="ghost act-btn" :class="{ on: logOn }" @click="emit('log', rule)"><AppIcon name="terminal" :size="12" />日志</button>
        <button class="ghost danger act-btn" @click="emit('remove', rule)"><AppIcon name="trash" :size="12" />删除</button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.card { border: 1px solid var(--border); border-radius: 8px; padding: 10px 12px; margin-bottom: 8px; background: var(--bg-elev); transition: border-color 0.15s; }
.card:hover { border-color: var(--border-strong); }
.head { display: flex; align-items: center; gap: 8px; }
.name { font-weight: 600; font-size: var(--fs-13); color: var(--text); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.state { margin-left: auto; font-size: var(--fs-11); color: var(--text-faint); white-space: nowrap; }
.state.on { color: var(--success); }
.state.warn { color: var(--warning); }
.state.err { color: var(--danger); }
.toggle-btn { height: calc(24px * var(--ui-scale)); font-size: var(--fs-12); padding: 0 10px; white-space: nowrap; flex-shrink: 0; }
.dot { width: 8px; height: 8px; border-radius: 50%; flex-shrink: 0; }
.dot.on { background: var(--success); }
.dot.warn { background: var(--warning); }
.dot.err { background: var(--danger); }
.dot.off { background: var(--text-faint); }
.badge { font-size: var(--fs-11); padding: 1px 6px; border-radius: 10px; border: 1px solid var(--border); background: var(--surface); color: var(--text-dim); white-space: nowrap; }
.badge.ok { color: var(--text-dim); }
.badge.warn { color: var(--warning); border-color: var(--warning); background: var(--warning-soft); }
.badge.err { color: var(--danger); border-color: var(--danger); background: var(--danger-soft); }
.path-line { margin-top: 6px; color: var(--text-dim); font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace; font-size: var(--fs-12); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.counts { display: flex; gap: 6px; flex-wrap: wrap; align-items: center; margin-top: 6px; color: var(--text-dim); font-size: var(--fs-11); font-variant-numeric: tabular-nums; }
.metric { padding: 1px 6px; border-radius: 4px; background: var(--surface); }
.metric b { font-weight: 600; color: var(--text); }
.metric.warn { color: var(--warning); background: var(--warning-soft); }
.metric.warn b { color: var(--warning); }
.metric.err { color: var(--danger); background: var(--danger-soft); }
.metric.err b { color: var(--danger); }
.counts .align { color: var(--accent); }
.counts .current { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; max-width: 36ch; color: var(--text-faint); }
.actions { display: flex; gap: 6px; align-items: center; flex-wrap: wrap; margin-top: 8px; padding-top: 6px; border-top: 1px solid var(--surface); }
.actions-right { display: flex; gap: 4px; margin-left: auto; }
.act-btn { height: calc(22px * var(--ui-scale)); font-size: var(--fs-11); padding: 0 7px; white-space: nowrap; }
.ghost.on { color: var(--accent); border-color: var(--accent); background: var(--accent-soft); }
.ghost.warn-btn { color: var(--warning); border-color: var(--warning); background: var(--warning-soft); }
</style>
