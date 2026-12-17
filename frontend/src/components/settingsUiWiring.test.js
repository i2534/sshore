// README 与 UI 一致性（M9 降级项）：SettingsDialog 的 auto_reconnect_default 控件、
// ForwardView 的 auto_reconnect 复选框。
import { describe, it, expect } from 'vitest'
import { readFileSync } from 'node:fs'

const read = (f) => readFileSync(new URL('./' + f, import.meta.url), 'utf8')

describe('设置与转发表单补齐缺失控件', () => {
  it('SettingsDialog 有 autoReconnectDefault 复选框，且其变更进入保存 watch 列表', () => {
    const src = read('SettingsDialog.vue')
    expect(src).toContain('v-model="store.autoReconnectDefault"')
    expect(src).toContain('新建同步规则默认断线自动重连')
    const watchBlock = src.slice(src.indexOf('watch('), src.indexOf('</script>'))
    expect(watchBlock).toContain('store.autoReconnectDefault')
  })

  it('ForwardView 表单有 auto_reconnect 复选框', () => {
    const src = readFileSync(new URL('../views/ForwardView.vue', import.meta.url), 'utf8')
    expect(src).toContain('v-model="form.auto_reconnect"')
    expect(src).toContain('断线自动重连')
  })
})
