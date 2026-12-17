// 绑定完整性：wailsjs 的 GetConfigStatus 必须真正转发到窗口上的 Go 绑定。
import { describe, it, expect, vi } from 'vitest'
import { GetConfigStatus } from '../wailsjs/go/main/App'

describe('wailsjs App.GetConfigStatus 绑定', () => {
  it('调用 window.go.main.App.GetConfigStatus()', async () => {
    const fn = vi.fn(async () => ({ read_only: true }))
    vi.stubGlobal('window', { go: { main: { App: { GetConfigStatus: fn } } } })
    await expect(GetConfigStatus()).resolves.toEqual({ read_only: true })
    expect(fn).toHaveBeenCalledTimes(1)
    vi.unstubAllGlobals()
  })
})
