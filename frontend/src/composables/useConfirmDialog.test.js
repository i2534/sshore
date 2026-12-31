// @vitest-environment happy-dom
import { describe, it, expect } from 'vitest'
import { mount } from '@vue/test-utils'
import { defineComponent, h, nextTick } from 'vue'
import AppDialog from '../components/AppDialog.vue'
import { useConfirmDialog } from './useConfirmDialog'

function mountHarness() {
  let api
  const Host = defineComponent({
    setup() {
      api = useConfirmDialog()
      return () => h(AppDialog, {
        visible: api.dialog.value.visible,
        mode: api.dialog.value.mode,
        title: api.dialog.value.title,
        message: api.dialog.value.message,
        placeholder: api.dialog.value.placeholder,
        initial: api.dialog.value.initial,
        onOk: api.onDialogOk,
        onCancel: api.onDialogCancel,
      })
    },
  })
  const wrapper = mount(Host)
  return { wrapper, api }
}

describe('useConfirmDialog + AppDialog 集成', () => {
  it('confirm 模式点「确认」必须 resolve 为 true（而非空串 ""）', async () => {
    const { wrapper, api } = mountHarness()
    const p = api.openConfirm('确认删除', '删除远程 1 项？')
    await nextTick()
    await wrapper.find('button.primary').trigger('click')
    await expect(p).resolves.toBe(true)
    expect(api.dialog.value.visible).toBe(false)
  })

  it('confirm 模式点「取消」resolve 为 null', async () => {
    const { wrapper, api } = mountHarness()
    const p = api.openConfirm('确认删除', '删除远程 1 项？')
    await nextTick()
    const buttons = wrapper.findAll('button')
    await buttons[1].trigger('click')
    await expect(p).resolves.toBeNull()
    expect(api.dialog.value.visible).toBe(false)
  })

  it('prompt 模式输入文本后点「确定」resolve 为输入内容', async () => {
    const { wrapper, api } = mountHarness()
    const p = api.openPrompt('重命名', '新名称：', 'old.txt')
    await nextTick()
    await wrapper.find('input.dinput').setValue('new.txt')
    await wrapper.find('button.primary').trigger('click')
    await expect(p).resolves.toBe('new.txt')
    expect(api.dialog.value.visible).toBe(false)
  })

  it('confirm 模式下直接调用 onDialogOk("") 仍 resolve 为 true', async () => {
    const { api } = mountHarness()
    const p = api.openConfirm('确认', '继续？')
    api.onDialogOk('')
    await expect(p).resolves.toBe(true)
  })
})
