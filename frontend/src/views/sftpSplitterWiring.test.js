// @vitest-environment happy-dom
// 底部面板分隔条的行为测试（迁移自原源码正则接线测试）：
// 使用 happy-dom + 真实 window 事件验证拖拽、blur 清理、Shift 让路与键盘夹取。
import { describe, it, expect, vi } from 'vitest'
import { readFileSync } from 'node:fs'
import { join } from 'node:path'
import { useVerticalSplitter } from '../composables/useVerticalSplitter'
import { LOG_DEFAULT_H, LOG_MIN_H, LOG_MAX_H } from '../utils/logpane'

const sftp = readFileSync(join(import.meta.dirname, 'SftpView.vue'), 'utf8')

describe('useVerticalSplitter 行为测试', () => {
  it('默认高度为 LOG_DEFAULT_H，仅左键拖拽进入 resize', () => {
    const sp = useVerticalSplitter()
    expect(sp.logHeight.value).toBe(LOG_DEFAULT_H)

    // 右键/中键不得进入 resize
    sp.onSplitterDown({ button: 2, clientY: 300, preventDefault: vi.fn() })
    window.dispatchEvent(new MouseEvent('mousemove', { clientY: 200 }))
    expect(sp.logHeight.value).toBe(LOG_DEFAULT_H)

    // 左键按下并上拖 50px → 高度 +50
    const pd = vi.fn()
    sp.onSplitterDown({ button: 0, clientY: 300, preventDefault: pd })
    expect(pd).toHaveBeenCalledTimes(1)
    window.dispatchEvent(new MouseEvent('mousemove', { clientY: 250 }))
    expect(sp.logHeight.value).toBe(LOG_DEFAULT_H + 50)

    sp.onSplitterUp()
    window.dispatchEvent(new MouseEvent('mousemove', { clientY: 100 }))
    expect(sp.logHeight.value).toBe(LOG_DEFAULT_H + 50)
  })

  it('窗口失焦（blur）兜底摘除 window 监听，避免鼠标移回窗口后无按键继续伸缩', () => {
    const sp = useVerticalSplitter()
    sp.onSplitterDown({ button: 0, clientY: 300, preventDefault: vi.fn() })
    window.dispatchEvent(new MouseEvent('mousemove', { clientY: 270 }))
    expect(sp.logHeight.value).toBe(LOG_DEFAULT_H + 30)

    window.dispatchEvent(new Event('blur'))
    window.dispatchEvent(new MouseEvent('mousemove', { clientY: 150 }))
    expect(sp.logHeight.value).toBe(LOG_DEFAULT_H + 30)
  })

  it('键盘调节：Shift+↑/↓ 让路，普通 ↑/↓ 分别 ±16 并 preventDefault 且受上下限夹取', () => {
    const sp = useVerticalSplitter(LOG_DEFAULT_H)
    const pdShift = vi.fn()
    sp.onSplitterKey({ shiftKey: true, key: 'ArrowUp', preventDefault: pdShift })
    expect(sp.logHeight.value).toBe(LOG_DEFAULT_H)
    expect(pdShift).not.toHaveBeenCalled()

    const pdUp = vi.fn()
    sp.onSplitterKey({ shiftKey: false, key: 'ArrowUp', preventDefault: pdUp })
    expect(sp.logHeight.value).toBe(LOG_DEFAULT_H + 16)
    expect(pdUp).toHaveBeenCalledTimes(1)

    const pdDown = vi.fn()
    sp.onSplitterKey({ shiftKey: false, key: 'ArrowDown', preventDefault: pdDown })
    expect(sp.logHeight.value).toBe(LOG_DEFAULT_H)
    expect(pdDown).toHaveBeenCalledTimes(1)

    // 夹取边界
    sp.logHeight.value = LOG_MAX_H
    sp.onSplitterKey({ shiftKey: false, key: 'ArrowUp', preventDefault: vi.fn() })
    expect(sp.logHeight.value).toBe(LOG_MAX_H)
    sp.logHeight.value = LOG_MIN_H
    sp.onSplitterKey({ shiftKey: false, key: 'ArrowDown', preventDefault: vi.fn() })
    expect(sp.logHeight.value).toBe(LOG_MIN_H)
  })

  it('SftpView 模板分隔条 DOM 契约与生命周期清理完整', () => {
    const i = sftp.indexOf('data-role="log-splitter"')
    expect(i).toBeGreaterThan(-1)
    const tag = sftp.slice(sftp.lastIndexOf('<', i), sftp.indexOf('>', i))
    expect(tag).toContain('role="separator"')
    expect(tag).toContain('aria-orientation="horizontal"')
    expect(tag).toContain('tabindex="0"')
    expect(tag).toContain('@mousedown="onSplitterDown"')
    expect(tag).toContain('@keydown="onSplitterKey"')
    expect(sftp).toContain(":style=\"{ height: logHeight + 'px' }\"")
    expect(sftp).toMatch(/\.bottompane\s*\{[^}]*flex:\s*none/)
    expect(sftp).not.toMatch(/\.bottompane\s*\{[^}]*height:\s*140px/)
    expect(sftp).not.toContain('localStorage')

    const grab = (name) => sftp.match(new RegExp(name + '\\(\\(\\)\\s*=>\\s*\\{([\\s\\S]*?)\\}\\)'))?.[1] || ''
    expect(grab('onDeactivated')).toContain('onSplitterUp()')
    expect(grab('onUnmounted')).toContain('onSplitterUp()')
  })
})
