<script setup>
import { ref, computed, watch, nextTick } from 'vue'
import { useLogStore } from '../stores/logs'
import { fmtLogTime, fmtLogFullTime } from '../utils/time'
import { sourceLabels, logMatches } from '../utils/logfilter'

const props = defineProps({
  // 可选:隧道规则列表(forward 视图传入)。有值时显示"按规则过滤"chips,
  // 每个规则可单独切换到只看它自己的日志;SFTP 视图不传则仅保留手动过滤。
  tunnels: { type: Array, default: () => [] },
  // 语义化别名（sync 视图传入 rules，兼容既有 tunnels 调用方）。
  rules: { type: Array, default: () => [] },
  // 可选:只显示这些 source_type 的事件(如 ['tunnel'] / ['sftp']);
  // 空数组 = 不过滤(全部类型)。无 source_type 的事件(视图本地错误)
  // 始终显示。
  sourceTypes: { type: Array, default: () => [] },
  // 视图级过滤作用域（'forward' / 'sync' / 'sftp'）：每个面板独立保存过滤条件，
  // 不再共用全局 filterSource，避免在转发页筛规则后把同步页日志滤空。
  scope: { type: String, default: '' },
  // 底部 Tab 是否激活（N3）：切回日志 Tab 时强制回到底部；其它视图默认激活。
  active: { type: Boolean, default: true },
})

const logStore = useLogStore()
const linesEl = ref(null)
// 用户是否停留在底部附近:是→新日志自动滚动;向上翻阅历史时不打扰。
const stick = ref(true)

const sourceItems = computed(() => (props.rules.length ? props.rules : props.tunnels))

const chips = computed(() =>
  sourceItems.value.map(t => ({ id: t.id, label: t.name || t.host })).filter(c => c.label))

// 当前 scope 的过滤条件；无 scope 时退回 store 的 legacy 字段（兼容旧调用）。
const filter = computed(() => ({
  source: logStore.sourceFor(props.scope),
  level: logStore.levelFor(props.scope),
}))
// 规则/隧道元信息：id → { name, host }，用于按名称/主机匹配与展示。
const labels = computed(() => sourceLabels(sourceItems.value))

// 输入框显示：若当前过滤值恰好是某条规则的 id，显示规则名而非 32 位 id。
const displaySource = computed(() => {
  const s = filter.value.source
  if (!s) return ''
  const t = sourceItems.value.find(t => t.id === s)
  return t ? (t.name || t.host) : s
})

// 视图内可见日志:按 source_type 过滤(转发面板看不到 SFTP 日志,反之亦然)；
// 来源过滤按规则名/主机/id 匹配（见 utils/logfilter）。
const visibleLogs = computed(() => {
  const f = filter.value
  return logStore.logs.filter((l) => {
    if (props.sourceTypes.length && l.source_type && !props.sourceTypes.includes(l.source_type)) return false
    return logMatches(l, f, labels.value)
  })
})

function toggleChip(id) {
  logStore.toggleFilterSource(props.scope, id)
}

function onScroll() {
  const el = linesEl.value
  if (!el) return
  stick.value = el.scrollHeight - el.scrollTop - el.clientHeight < 40
}

function scrollToBottom() {
  const el = linesEl.value
  if (el) el.scrollTop = el.scrollHeight
}

// M18：满 1000 条后 length 恒定，改监听最新一条的引用（每次 push 都是新对象，
// 即使 splice 掉首条，末条引用仍变化），保证新日志到达时仍能滚动。
watch(() => visibleLogs.value[visibleLogs.value.length - 1] || null, async () => {
  if (!stick.value) return
  await nextTick()
  scrollToBottom()
})

// 切回日志 Tab 时强制回到底部（N3）。
watch(() => props.active, async (v) => {
  if (!v) return
  stick.value = true
  await nextTick()
  scrollToBottom()
})

// 切换过滤条件后强制回到底部。
watch(() => [filter.value.source, filter.value.level], async () => {
  stick.value = true
  await nextTick()
  scrollToBottom()
})
</script>

<template>
  <div class="logpanel">
    <div v-if="chips.length" class="chips">
      <button :class="['chip', { active: !filter.source }]" @click="logStore.setFilterSource(scope, '')">全部</button>
      <button
        v-for="c in chips" :key="c.id"
        :class="['chip', { active: filter.source === c.id }]"
        @click="toggleChip(c.id)"
      >{{ c.label }}</button>
    </div>
    <div class="logbar">
      <input
        :value="displaySource"
        @input="logStore.setFilterSource(scope, $event.target.value)"
        placeholder="按来源筛选（规则名/主机）"
      />
      <select :value="filter.level" @change="logStore.setFilterLevel(scope, $event.target.value)">
        <option value="">全部</option>
        <option value="info">INFO</option>
        <option value="warn">WARN</option>
        <option value="error">ERROR</option>
      </select>
      <button @click="logStore.clear()">清空</button>
    </div>
    <div ref="linesEl" class="loglines" @scroll="onScroll">
      <div v-for="(l, i) in visibleLogs" :key="i" :class="['logrow', 'level-' + l.level]">
        <span class="log-ts" :title="fmtLogFullTime(l.ts)">{{ fmtLogTime(l.ts) }}</span>
        <span class="log-lvl">[{{ l.level.toUpperCase() }}]</span>
        <span class="log-msg">{{ l.message }}</span>
      </div>
    </div>
  </div>
</template>

<style scoped>
.logpanel { display: flex; flex-direction: column; height: 100%; }
.chips { display: flex; flex-wrap: wrap; gap: 6px; margin-bottom: 6px; }
.chip {
  height: auto; font-size: var(--fs-12); padding: 3px 8px; border-radius: 10px;
  background: transparent; border: 1px solid var(--border); color: var(--text-dim);
  cursor: pointer;
}
.chip:hover { background: var(--surface-hover); color: var(--text); }
.chip.active { background: var(--accent); border-color: var(--accent); color: var(--on-accent); }
.logbar { display: flex; gap: 8px; margin-bottom: 6px; }
/* header(过滤栏)控件与日志行统一字号，避免反差过大 */
.logbar input, .logbar select, .logbar button { font-size: var(--fs-12); }
.logbar input, .logbar button { padding: 4px 8px; }
.logbar select { padding: 4px 24px 4px 8px; } /* 右侧给自定义下拉箭头留位 */
.loglines { flex: 1; overflow: auto; font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace; font-size: var(--fs-12); line-height: 1.55; color: var(--text-dim); }
.logrow { display: flex; gap: 6px; padding: 1px 4px; border-radius: 3px; }
.logrow:hover { background: var(--surface-hover); }
.log-ts { color: var(--text-faint); flex-shrink: 0; font-variant-numeric: tabular-nums; }
.log-lvl { font-weight: 600; flex-shrink: 0; }
.log-msg { min-width: 0; word-break: break-word; color: var(--text-dim); }
.level-error .log-lvl, .level-error .log-msg { color: var(--danger); }
.level-warn .log-lvl, .level-warn .log-msg { color: var(--warning); }
</style>
