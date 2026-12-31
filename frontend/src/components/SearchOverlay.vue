<script setup>
import { ref, watch, nextTick, onUnmounted } from 'vue'
import { EventsOn } from '../../wailsjs/runtime/runtime'
import { SftpSearch, LocalSearch, SearchCancel } from '../../wailsjs/go/main/App'
import { EMPTY_PATTERN_HINT, shouldSearch } from '../utils/searchbox'
import { isImeCommit } from '../utils/pathbar'

const props = defineProps({
  visible: Boolean,
  scope: { type: String, default: 'remote' },
  host: { type: String, default: '' },
  root: { type: String, default: '/' },
})
// 'failed'：搜索（远程操作）失败也要通知父层 —— 深搜失败原来只写浮层内的 errorText，
// 死链下面板仍显示「已连接」，正是本次要消灭的"假已连接"（spec §8.4 第 13 项）。
const emit = defineEmits(['close', 'open-hit', 'failed'])

const pattern = ref('')
const patternInput = ref(null)
const running = ref(false)
const hits = ref([])
const scanned = ref(0)
const unreadable = ref(0)
const truncated = ref(false)
const cancelled = ref(false)
const errorText = ref('')
const hint = ref(EMPTY_PATTERN_HINT)
let seq = 0
let offProgress = null

function title() {
  return props.scope === 'remote'
    ? '🔍 在 ' + props.host + ' : ' + props.root + ' 下递归搜索'
    : '🔍 在 ' + props.root + ' 下递归搜索'
}

async function run(ev) {
  // IME 守卫必须挂在 keydown（@keydown.enter）上：WebKit 在 compositionend 之后补发的
  // keyup 上 isComposing=false，keyup 版守卫等于没有（见 utils/pathbar.isImeCommit）。
  if (isImeCommit(ev)) return
  // 空模式不查询：后端把空 pattern 解释为「匹配全部」（internal/sftp/search.go 的注释），
  // 一打开就查 = 无条件全量扫描 + 最多 500 条命中，见 utils/searchbox.js。
  if (!shouldSearch(pattern.value)) {
    // 清空态的守卫：先清掉上一次搜索的残留（错误/命中/进度），再 return，全程不发请求。
    // 否则上一次报错后清空输入回车，模板 v-if="errorText" 会优先显示旧错误而不是提示。
    errorText.value = ''
    hits.value = []
    scanned.value = 0
    hint.value = EMPTY_PATTERN_HINT
    return
  }
  hint.value = ''
  const id = 's' + (++seq)
  running.value = true
  cancelled.value = false
  errorText.value = ''
  hits.value = []
  scanned.value = 0
  const req = { id, root: props.root, pattern: pattern.value, maxDepth: 5, limit: 500 }
  try {
    const out = props.scope === 'remote'
      ? await SftpSearch({ ...req, host: props.host })
      : await LocalSearch(req)
    if (id !== 's' + seq) return
    hits.value = (out && out.hits) || []
    scanned.value = (out && out.scanned) || 0
    unreadable.value = (out && out.unreadable) || 0
    truncated.value = !!(out && out.truncated)
    cancelled.value = !!(out && out.cancelled)
  } catch (e) {
    if (id === 's' + seq) {
      errorText.value = String(e)
      // 仅远端搜索失败才上抛走连接失效复核；本地搜索报错不得触发远端探活（H14）。
      if (props.scope === 'remote') emit('failed', e)
    }
  } finally {
    if (id === 's' + seq) running.value = false // 过期响应不得清掉新搜索的运行态
  }
}

function cancel() {
  SearchCancel('s' + seq)
  seq++ // 作废在途响应，避免迟到结果覆盖新搜索会话（M19）
  running.value = false
  cancelled.value = true
}

watch(() => props.visible, (v) => {
  if (v) {
    // 聚焦输入框：模态框现在**只能**靠显式按钮关闭（设计 §5），聚焦只为让用户直接输入。
    nextTick(() => { if (patternInput.value) patternInput.value.focus() })
    pattern.value = ''
    hits.value = []
    scanned.value = 0
    unreadable.value = 0
    truncated.value = false
    cancelled.value = false
    errorText.value = ''
    // 打开即提示「先输入」；这里不再自动发起搜索 —— 空模式全量搜索正是「列表太长」的根因
    hint.value = EMPTY_PATTERN_HINT
    running.value = false // 不自动搜索了，运行态必须是干净的（防将来重入留下 stale 的"搜索中…"）
    if (offProgress) { offProgress(); offProgress = null }
    offProgress = EventsOn('sftp:search-progress', (p) => { if (p && p.id === 's' + seq) scanned.value = p.scanned })
  } else {
    // 关闭即取消：否则远端 BFS 会继续空跑（spec §8.2）。
    SearchCancel('s' + seq)
    seq++ // 关闭即作废在途响应，重开时旧结果不得覆盖新会话（M19）
    running.value = false
    if (offProgress) { offProgress(); offProgress = null }
  }
})

onUnmounted(() => {
  SearchCancel('s' + seq)
  if (offProgress) { offProgress(); offProgress = null }
})
</script>

<template>
  <div v-if="visible" class="ui-overlay search-overlay" @keydown.stop>
    <div class="panel">
      <div class="head">
        <span class="ftitle">{{ title() }}</span>
        <span v-if="running && scope === 'remote'" class="dim">搜索中… 已扫描 {{ scanned }} 个目录</span>
        <button v-if="running" @click="cancel">取消</button>
        <button @click="emit('close')">关闭</button>
      </div>
      <div class="bar">
        <input ref="patternInput" v-model="pattern" placeholder="名称匹配（支持 * ?）" @keydown.enter.stop="run" />
        <button @click="run">搜索</button>
      </div>
      <p v-if="errorText" class="err">{{ errorText }}</p>
      <p v-else-if="hint" class="dim" data-role="hint">{{ hint }}</p>
      <p v-else class="dim">
        命中 {{ hits.length }} 项<template v-if="truncated"> · 触发上限（最多 500 条）</template>
        <template v-if="unreadable"> · {{ unreadable }} 个目录不可读</template>
        <template v-if="cancelled"> · 已取消（结果为已扫描部分）</template>
      </p>
      <ul class="hits" data-role="hits">
        <li v-for="h in hits" :key="h.path" @dblclick="emit('open-hit', h)">
          <span class="p">{{ h.isDir ? '📁' : '📄' }} {{ h.path }}</span>
          <span class="s">{{ h.size || '—' }}</span>
          <span class="t">{{ h.modTime || '—' }}</span>
        </li>
      </ul>
    </div>
  </div>
</template>

<style scoped>
.panel { background: var(--bg-elev); border: 1px solid var(--border); border-radius: 8px; padding: 14px; width: 640px; max-height: 80vh; display: flex; flex-direction: column; text-align: left; }
.head { display: flex; gap: 8px; align-items: center; }
.ftitle { color: var(--text); font-weight: 600; flex: 1; }
.bar { display: flex; gap: 8px; margin: 10px 0; }
.bar input { flex: 1; }
.dim { color: var(--text-faint); font-size: var(--fs-12); }
.err { color: var(--danger); font-size: var(--fs-12); }
.hits { list-style: none; margin: 0; padding: 0; overflow: auto; max-height: 46vh; font-family: monospace; font-size: var(--fs-12); }
.hits li { display: flex; gap: 10px; padding: 3px 4px; color: var(--text); cursor: pointer; }
.hits li:hover { background: var(--surface-hover); }
.hits .p { flex: 1; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.hits .s { width: 90px; text-align: right; color: var(--text-dim); }
.hits .t { width: 130px; text-align: right; color: var(--text-faint); }
</style>
