// AppDialog：打开聚焦/键盘隔离/IME 守卫/不覆盖未决 Promise 的前端契约。
import { describe, it, expect, vi } from 'vitest'
import { createSSRApp, h } from 'vue'
import { renderToString } from '@vue/server-renderer'
import { readFileSync } from 'node:fs'
import { runSetup } from '../views/sfcHarness'
import { isImeCommit } from '../utils/pathbar'
import { ref, watch, nextTick } from 'vue'
import AppDialog from './AppDialog.vue'

const src = readFileSync(new URL('./AppDialog.vue', import.meta.url), 'utf8')

describe('AppDialog 渲染与键盘隔离', () => {
  it('SSR 打开态：遮罩可聚焦（tabindex=-1），prompt 输入框存在', async () => {
    const html = await renderToString(createSSRApp({
      render: () => h(AppDialog, { visible: true, mode: 'prompt', title: '重命名', message: '新名称：', initial: 'a.txt' }),
    }))
    expect(html).toContain('tabindex="-1"')
    expect(html).toContain('class="ui-overlay"')
    expect(html).toContain('class="dinput"')
    expect(html).toContain('重命名')
  })

  it('打开时 nextTick 聚焦 overlay/输入框，并隔离 keydown（阻止底层 Delete/Ctrl+A 与 Esc 穿透）', () => {
    expect(src).toMatch(/watch\(\(\) => props\.visible, async \(v\) => \{/)
    expect(src).toContain('await nextTick()')
    expect(src).toContain('input.value.focus()')
    expect(src).toContain('overlay.value.focus()')
    expect(src).toContain('ref="overlay" tabindex="-1"')
    expect(src).toContain('@keydown="onOverlayKeydown"')
    expect(src).toContain('ev.stopPropagation()')
    // 只隔离键盘，不引入 Esc 关闭
    expect(src).not.toContain('keyup.esc')
    expect(src).toContain('ev.preventDefault(); return')
  })

  it('Enter 提交走 keydown + isImeCommit 守卫（中文输入法确认候选不触发提交）', async () => {
    expect(src).toContain('@keydown.enter.stop="confirm"')
    expect(src).toContain('isImeCommit(ev)')
    const props = { visible: true, mode: 'prompt', title: '', message: '', placeholder: '', initial: '' }
    const emit = vi.fn()
    const { confirm, value } = runSetup(new URL('./AppDialog.vue', import.meta.url), {
      ref, watch, nextTick, isImeCommit,
      defineProps: () => props,
      defineEmits: () => emit,
    }, ['confirm', 'value'])
    value.value = 'new-name'
    // 组合态 Enter：不提交
    confirm({ isComposing: true, keyCode: 13 })
    expect(emit).not.toHaveBeenCalled()
    // keyCode 229 哨兵：不提交
    confirm({ isComposing: false, keyCode: 229 })
    expect(emit).not.toHaveBeenCalled()
    // 普通 Enter：提交
    confirm({ isComposing: false, keyCode: 13 })
    expect(emit).toHaveBeenCalledWith('ok', 'new-name')
  })
})
