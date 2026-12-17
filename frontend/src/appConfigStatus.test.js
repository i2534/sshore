// H5 配置只读提示：App 挂载后主动拉取 GetConfigStatus，持久横幅展示路径/错误/备份状态。
import { describe, it, expect, beforeEach, vi } from 'vitest'
import { readFileSync } from 'node:fs'
import { ref, computed } from 'vue'
import { createSSRApp, h } from 'vue'
import { renderToString } from '@vue/server-renderer'
import { runSetup } from './views/sfcHarness'
import ConfigStatusBanner from './components/ConfigStatusBanner.vue'

const READONLY = {
  read_only: true,
  error: '解析 sshore.toml 失败: line 3',
  config_path: '/home/u/.config/sshore/sshore.toml',
  backup_path: '/home/u/.config/sshore/sshore.toml.bak-1',
  backup_ok: false,
}

function mountApp({ getConfigStatus, getAppInfo } = {}) {
  const hooks = { mounted: [], unmounted: [] }
  const settingsStore = { load: vi.fn(async () => {}), apply: vi.fn() }
  const updateStore = {
    info: {}, badgeVisible: false,
    ensureListening: vi.fn(), hydrate: vi.fn(async () => {}), stopListening: vi.fn(), acknowledge: vi.fn(),
  }
  const logStore = { add: vi.fn() }
  const win = { addEventListener: vi.fn(), removeEventListener: vi.fn(), dispatchEvent: vi.fn() }
  const doc = { title: '' }
  const v = runSetup(new URL('./App.vue', import.meta.url), {
    ref, computed,
    onMounted: (fn) => hooks.mounted.push(fn),
    onUnmounted: (fn) => hooks.unmounted.push(fn),
    EventsOn: vi.fn(() => () => {}),
    OnFileDrop: vi.fn(),
    OnFileDropOff: vi.fn(),
    dispatchSystemDrop: vi.fn(),
    GetAppInfo: getAppInfo || vi.fn(async () => ({ name: 'SSHore', version: '1.0.0' })),
    GetConfigStatus: getConfigStatus || vi.fn(async () => READONLY),
    useLogStore: () => logStore,
    useSettingsStore: () => settingsStore,
    useUpdateStore: () => updateStore,
    stateLabel: () => '',
    statusMessage: () => '',
    window: win,
    document: doc,
  }, ['configStatus', 'loadConfigStatus', 'active', 'fatal'])
  return { v, hooks }
}

const flush = () => new Promise((r) => setTimeout(r, 0))

describe('App 配置只读状态拉取（H5）', () => {
  beforeEach(() => vi.clearAllMocks())

  it('挂载后主动调用 GetConfigStatus，并把只读状态写入 configStatus', async () => {
    const getConfigStatus = vi.fn(async () => READONLY)
    const { v, hooks } = mountApp({ getConfigStatus })
    hooks.mounted[0]()
    await flush()
    expect(getConfigStatus).toHaveBeenCalledTimes(1)
    expect(v.configStatus.value).toEqual(READONLY)
  })

  it('GetConfigStatus 失败不阻断界面：configStatus 保持 null，不抛未处理异常', async () => {
    const getConfigStatus = vi.fn(async () => { throw new Error('旧后端无此绑定') })
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => {})
    const { v, hooks } = mountApp({ getConfigStatus })
    await expect(Promise.resolve(hooks.mounted[0]())).resolves.not.toThrow()
    await flush()
    expect(v.configStatus.value).toBe(null)
    errSpy.mockRestore()
  })
})

describe('ConfigStatusBanner 持久只读警告', () => {
  it('read_only=true：显示路径/错误/备份状态，且没有关闭按钮', async () => {
    const html = await renderToString(createSSRApp({
      render: () => h(ConfigStatusBanner, { status: READONLY }),
    }))
    expect(html).toContain('data-role="config-readonly"')
    expect(html).toContain('配置只读模式')
    expect(html).toContain(READONLY.error)
    expect(html).toContain(READONLY.config_path)
    expect(html).toContain(READONLY.backup_path)
    expect(html).toContain('备份失败')
    expect(html).not.toMatch(/<button/)
  })

  it('backup_ok=true 显示已备份到备份路径；非只读/空状态不渲染', async () => {
    const okHtml = await renderToString(createSSRApp({
      render: () => h(ConfigStatusBanner, { status: { ...READONLY, backup_ok: true } }),
    }))
    expect(okHtml).toContain('已备份到 ' + READONLY.backup_path)
    const normal = await renderToString(createSSRApp({
      render: () => h(ConfigStatusBanner, { status: { read_only: false, error: '', config_path: '/c', backup_path: '', backup_ok: true } }),
    }))
    expect(normal).not.toContain('config-readonly')
    const empty = await renderToString(createSSRApp({ render: () => h(ConfigStatusBanner) }))
    expect(empty).not.toContain('config-readonly')
  })

  it('App.vue 模板挂载了持久横幅（不在可关闭 fatal 横幅内）', () => {
    const src = readFileSync(new URL('./App.vue', import.meta.url), 'utf8')
    expect(src).toContain('<ConfigStatusBanner :status="configStatus" />')
    expect(src).toContain('import { GetAppInfo, GetConfigStatus }')
    expect(src).toContain('loadConfigStatus()')
  })
})
