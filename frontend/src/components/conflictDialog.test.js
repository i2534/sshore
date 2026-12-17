// 决策 C：目录冲突时 ConflictDialog 隐藏/禁用「覆盖全部」并说明原因；纯文件冲突保留覆盖。
import { describe, it, expect, vi } from 'vitest'
import { createSSRApp, h } from 'vue'
import { renderToString } from '@vue/server-renderer'
import { ref, watch, nextTick } from 'vue'
import { runSetup } from '../views/sfcHarness'
import ConflictDialog from './ConflictDialog.vue'
import { POLICY_SKIP, POLICY_OVERWRITE, POLICY_RENAME } from '../utils/batch'

const render = (props) => renderToString(createSSRApp({ render: () => h(ConflictDialog, props) }))

describe('ConflictDialog · 目录冲突禁用覆盖', () => {
  const base = { visible: true, target: '/dst', total: 2, conflicts: ['dirA', 'a.txt'], hiddenSelected: 0 }

  it('纯文件冲突（allowOverwrite 默认 true）：显示「覆盖全部/跳过/另存副本」三选项', async () => {
    const html = await render(base)
    expect(html).toContain('覆盖全部')
    expect(html).toContain('跳过已存在项')
    expect(html).toContain('另存副本')
    expect(html).not.toContain('overwrite-disabled')
  })

  it('含目录冲突（allowOverwrite=false）：隐藏覆盖全部、保留跳过/另存副本，并说明原因', async () => {
    const html = await render({ ...base, allowOverwrite: false })
    expect(html).not.toContain('覆盖全部')
    expect(html).toContain('跳过已存在项')
    expect(html).toContain('另存副本')
    expect(html).toContain('data-role="overwrite-disabled"')
    expect(html).toContain('目录')
  })

  it('allowOverwrite=false 时有效策略被钳制为跳过，绝不下发 overwrite', async () => {
    const emit = vi.fn()
    const { effectivePolicy, policy } = runSetup(new URL('./ConflictDialog.vue', import.meta.url), {
      ref, watch, nextTick,
      defineProps: () => ({ ...base, allowOverwrite: false, overwriteReason: '' }),
      defineEmits: () => emit,
      POLICY_SKIP, POLICY_OVERWRITE, POLICY_RENAME,
    }, ['effectivePolicy', 'policy'])
    policy.value = POLICY_OVERWRITE
    expect(effectivePolicy()).toBe(POLICY_SKIP)
  })

  it('纯文件冲突允许覆盖：effectivePolicy 返回 overwrite；无冲突恒为 skip', async () => {
    const { effectivePolicy, policy } = runSetup(new URL('./ConflictDialog.vue', import.meta.url), {
      ref, watch, nextTick,
      defineProps: () => ({ ...base, allowOverwrite: true, overwriteReason: '' }),
      defineEmits: () => vi.fn(),
      POLICY_SKIP, POLICY_OVERWRITE, POLICY_RENAME,
    }, ['effectivePolicy', 'policy'])
    policy.value = POLICY_OVERWRITE
    expect(effectivePolicy()).toBe(POLICY_OVERWRITE)
  })
})
