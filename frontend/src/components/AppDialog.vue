<script setup>
import { ref, watch, nextTick } from 'vue'
import { isImeCommit } from '../utils/pathbar'

const props = defineProps({
  visible: Boolean,
  mode: { type: String, default: 'confirm' }, // confirm | prompt
  title: { type: String, default: '' },
  message: { type: String, default: '' },
  placeholder: { type: String, default: '' },
  initial: { type: String, default: '' },
})
const emit = defineEmits(['ok', 'cancel'])

const value = ref('')
const overlay = ref(null)
const input = ref(null)

// 打开时把焦点收进模态框：prompt 聚焦输入框，confirm 聚焦遮罩（tabindex=-1）。
// 焦点留在底层列表会让全局 keydown 的 Delete/Ctrl+A 继续作用在文件面板，甚至再弹一个
// 对话框覆盖 dialogResolve 导致前一个 Promise 永久悬挂。
watch(() => props.visible, async (v) => {
  if (!v) return
  value.value = props.initial || ''
  await nextTick()
  if (props.mode === 'prompt' && input.value) {
    input.value.focus()
    if (typeof input.value.select === 'function') input.value.select()
  } else if (overlay.value) {
    overlay.value.focus()
  }
})

// 键盘事件隔离：模态框打开期间在遮罩层吞掉冒泡，底层的全局 Delete/Ctrl+A 不再触发。
function onOverlayKeydown(ev) {
  ev.stopPropagation()
  if (ev.key === 'Escape') { ev.preventDefault(); return } // 只能显式按钮关闭，不提供 Esc 关闭
  if (ev.key === 'Enter' && props.mode === 'confirm') {
    ev.preventDefault()
    confirm(ev)
  }
}

function confirm(ev) {
  if (isImeCommit(ev)) return // 中文输入法确认候选的 Enter 不得提交（WebKit 在 compositionend 后仍补发 keyup）
  if (props.mode === 'prompt' && !value.value.trim()) return
  emit('ok', props.mode === 'prompt' ? value.value : true)
}
</script>

<template>
  <div v-if="visible" ref="overlay" tabindex="-1" class="ui-overlay" @keydown="onOverlayKeydown">
    <div class="dialog" role="dialog">
      <div class="dtitle">{{ title }}</div>
      <p class="dmsg">{{ message }}</p>
      <input
        v-if="mode === 'prompt'"
        ref="input"
        v-model="value"
        class="dinput"
        :placeholder="placeholder"
        @keydown.enter.stop="confirm"
      />
      <div class="dbtns">
        <button class="primary" @click="confirm">{{ mode === 'prompt' ? '确定' : '确认' }}</button>
        <button @click="emit('cancel')">取消</button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.dialog { background: var(--bg-elev); border: 1px solid var(--border); border-radius: 8px; padding: 20px; width: 360px; box-shadow: 0 8px 32px rgba(0,0,0,0.5); }
.dtitle { font-weight: 600; color: var(--text); margin-bottom: 8px; }
.dmsg { color: var(--text-dim); margin: 0 0 12px; font-size: var(--fs-14); }
.dinput { width: 100%; box-sizing: border-box; padding: 8px 10px; background: var(--bg); border: 1px solid var(--border); border-radius: 6px; color: var(--text); margin-bottom: 12px; }
.dinput:focus { border-color: var(--accent); outline: none; }
.dbtns { display: flex; gap: 8px; justify-content: flex-end; }
.primary { background: var(--accent); border-color: var(--accent); color: var(--on-accent); }
.primary:hover { background: var(--accent-hover); }
</style>
