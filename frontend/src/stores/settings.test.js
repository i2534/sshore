import { describe, it, expect, beforeEach, beforeAll, vi } from 'vitest'
import { setActivePinia, createPinia } from 'pinia'
import {
  useSettingsStore,
  THEMES,
  FONT_SCALES,
  LATIN_FONTS,
  CJK_FONTS,
  latinStack,
  cjkStack,
} from './settings'

// 把 Wails 绑定挡在测试之外：store 的 load()/save() 会直接调用
// GetSettings/SetSettings/SyncWindowBackground，真跑到它们会去摸 window.go。
// vi.hoisted 让假后端在 vi.mock 工厂之前就绪（仓库此前没有 mock 绑定的先例）。
const backend = vi.hoisted(() => ({
  settings: {},
  saved: [],
  onSave: null,
}))
vi.mock('../../wailsjs/go/app/App', () => ({
  GetSettings: async () => backend.settings,
  SetSettings: async (payload) => { if (backend.onSave) await backend.onSave(payload); backend.saved.push(payload) },
  SyncWindowBackground: async () => {},
}))

// load() 经 apply()/ensureSystemListener() 触碰 DOM；node 环境补最小 stub。
beforeAll(() => {
  globalThis.window = { matchMedia: () => null }
  globalThis.document = { documentElement: { setAttribute() {}, style: { setProperty() {} } } }
})

describe('settings option tables', () => {
  it('每个选项都有 value/label/stack 三元组', () => {
    for (const list of [LATIN_FONTS, CJK_FONTS]) {
      for (const f of list) {
        expect(f).toHaveProperty('value')
        expect(f).toHaveProperty('label')
        expect(f).toHaveProperty('stack')
        expect(f.stack.length).toBeGreaterThan(0)
      }
    }
    expect(THEMES.map((t) => t.value)).toEqual(['dark', 'light', 'system'])
    expect(FONT_SCALES.map((f) => f.value)).toEqual([0.9, 1, 1.15])
  })

  it('拉丁字体栈映射：系统默认与指定字体', () => {
    expect(latinStack('')).toContain('Segoe UI')
    expect(latinStack('inter')).toBe("'Inter'")
    expect(latinStack('nunito')).toBe("'Nunito'")
    expect(latinStack('unknown')).toContain('Segoe UI') // 未知键回退默认
  })

  it('中文字体栈映射：系统默认与指定字体', () => {
    expect(cjkStack('')).toContain('PingFang SC')
    expect(cjkStack('yahei')).toBe("'Microsoft YaHei'")
    expect(cjkStack('pingfang')).toBe("'PingFang SC'")
    expect(cjkStack('noto')).toContain('Noto Sans SC')
    expect(cjkStack('unknown')).toContain('PingFang SC')
  })
})

describe('settings store defaults', () => {
  beforeEach(() => setActivePinia(createPinia()))

  it('出厂默认：system 主题、标准字号、字体系统默认、启动自动连接开启', () => {
    const s = useSettingsStore()
    expect(s.theme).toBe('system')
    expect(s.fontScale).toBe(1)
    expect(s.latinFont).toBe('')
    expect(s.cjkFont).toBe('')
    expect(s.autoStartOnLaunch).toBe(true)
    expect(s.autoReconnectDefault).toBe(true)
    expect(s.loaded).toBe(false)
  })
})

describe('settings store auto_reconnect_default 往返', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    backend.settings = {}
    backend.saved.length = 0
  })

  it('save() 必须回传 auto_reconnect_default（漏掉该字段即失败）', async () => {
    const s = useSettingsStore()
    s.autoReconnectDefault = true
    await s.save()
    expect(backend.saved).toHaveLength(1)
    expect(backend.saved[0]).toHaveProperty('auto_reconnect_default')
    expect(backend.saved[0].auto_reconnect_default).toBe(true)
  })

  it('load() 把后端的 true 读进 autoReconnectDefault', async () => {
    backend.settings = { auto_reconnect_default: true }
    const s = useSettingsStore()
    await s.load()
    expect(s.autoReconnectDefault).toBe(true)
  })

  it('load() 不得把后端的显式 false 强转为 true', async () => {
    backend.settings = { auto_reconnect_default: false }
    const s = useSettingsStore()
    await s.load()
    expect(s.autoReconnectDefault).toBe(false)
  })

  it('load() 缺字段（undefined）时按 true 兜底，与 !== false 语义一致', async () => {
    backend.settings = {}
    const s = useSettingsStore()
    await s.load()
    expect(s.autoReconnectDefault).toBe(true)
  })

  it('改值后 save() 原样保持：false→false、true→true', async () => {
    const s = useSettingsStore()
    s.autoReconnectDefault = false
    await s.save()
    expect(backend.saved[backend.saved.length - 1].auto_reconnect_default).toBe(false)
    s.autoReconnectDefault = true
    await s.save()
    expect(backend.saved[backend.saved.length - 1].auto_reconnect_default).toBe(true)
  })
})

describe('settings store sftp_transport 往返', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    backend.settings = {}
    backend.saved.length = 0
  })

  it('save 必须带上 sftp_transport，否则 SetSettings 整结构覆盖会把它清空', async () => {
    const store = useSettingsStore()
    store.sftpTransport = 'gosftp'
    await store.save()
    expect(backend.saved.at(-1).sftp_transport).toBe('gosftp')
  })

  it('load 读回 sftp_transport', async () => {
    backend.settings = { sftp_transport: 'batch' }
    const store = useSettingsStore()
    await store.load()
    expect(store.sftpTransport).toBe('batch')
  })
})

describe('settings store 保存串行化', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    backend.settings = {}
    backend.saved.length = 0
    backend.onSave = null
  })

  it('并发 save() 串行执行，后一次在前一次完成后才发出，且最终落盘为最新值', async () => {
    const s = useSettingsStore()
    let release
    const gates = []
    backend.onSave = () => {
      if (gates.length === 0) {
        return new Promise((resolve) => { release = resolve; gates.push(true) })
      }
      return Promise.resolve()
    }
    s.theme = 'dark'
    const p1 = s.save()
    await Promise.resolve() // 让第一次 save 的 SetSettings 真正开始（进入 pending）
    expect(backend.saved.length).toBe(0)
    s.theme = 'light'
    const p2 = s.save()
    // 第一次未完成前，第二次不会发出 SetSettings
    await Promise.resolve()
    await Promise.resolve()
    expect(backend.saved.length).toBe(0)
    release()
    await Promise.all([p1, p2])
    expect(backend.saved.length).toBe(2)
    expect(backend.saved[0].theme).toBe('dark')
    expect(backend.saved[1].theme).toBe('light')
  })
})

// Task 15：4 个更新设置字段 + 「跳过双写」修复。save() 只回传 7 个旧字段会让
// 后端 SetSettings（整结构覆盖）把 4 个更新字段清零（spec §6 第 2/3 条）。
describe('settings store 更新字段（Task 15）', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    backend.settings = {}
    backend.saved.length = 0
  })

  it('load() 缺字段时按默认：auto=true / 12h / 空跳过 / 空源', async () => {
    const s = useSettingsStore()
    await s.load()
    expect(s.updateCheckAuto).toBe(true)
    expect(s.updateCheckIntervalHours).toBe(12)
    expect(s.updateSkippedVersion).toBe('')
    expect(s.updateSource).toBe('')
  })

  it('load() 读入显式值，update_check_auto 的 false 与 interval=0（关闭轮询）不被强转', async () => {
    backend.settings = {
      update_check_auto: false,
      update_check_interval_hours: 0,
      update_skipped_version: 'v0.7.0',
      update_source: 'https://mirror.example.com',
    }
    const s = useSettingsStore()
    await s.load()
    expect(s.updateCheckAuto).toBe(false)
    expect(s.updateCheckIntervalHours).toBe(0)
    expect(s.updateSkippedVersion).toBe('v0.7.0')
    expect(s.updateSource).toBe('https://mirror.example.com')
  })

  it('save() 必须回传全部 4 个更新字段（漏掉任一即被后端清零）', async () => {
    const s = useSettingsStore()
    s.updateCheckAuto = false
    s.updateCheckIntervalHours = 48
    s.updateSkippedVersion = '0.9.0'
    s.updateSource = 'https://mirror.example.com'
    s.updateProxy = 'socks5://127.0.0.1:10808'
    await s.save()
    expect(backend.saved.at(-1)).toMatchObject({
      update_check_auto: false,
      update_check_interval_hours: 48,
      update_skipped_version: '0.9.0',
      update_source: 'https://mirror.example.com',
      update_proxy: 'socks5://127.0.0.1:10808',
    })
  })

  it("跳过版本不会被后续的主题保存清掉（评审发现的真实缺陷）", async () => {
    backend.settings = {
      theme: "system", font_scale: 1,
      update_check_auto: true, update_check_interval_hours: 12,
      update_skipped_version: "0.7.0", update_source: "",
    };
    const s = useSettingsStore();
    await s.load();          // 前端拿到含 0.7.0 的快照
    s.theme = "dark";
    await s.save();          // 全量回写
    expect(backend.saved.at(-1).update_skipped_version).toBe("0.7.0");
  });

  it("跳过版本会在动作后被重读进前端快照", async () => {
    backend.settings = { update_skipped_version: "" };
    const s = useSettingsStore();
    await s.load();
    backend.settings = { update_skipped_version: "0.8.0" };  // 后端被 SkipeVersion 直接改了
    await s.load();
    expect(s.updateSkippedVersion).toBe("0.8.0");
  });

  it('resetUpdateSettings() 把 4 个字段复位为默认（auto=true / 12h / 空跳过 / 空源）', () => {
    const s = useSettingsStore()
    s.updateCheckAuto = false
    s.updateCheckIntervalHours = 168
    s.updateSkippedVersion = '0.9.0'
    s.updateSource = 'https://mirror.example.com'
    s.updateProxy = 'http://127.0.0.1:10809'
    s.resetUpdateSettings()
    expect(s.updateCheckAuto).toBe(true)
    expect(s.updateCheckIntervalHours).toBe(12)
    expect(s.updateSkippedVersion).toBe('')
    expect(s.updateSource).toBe('')
    expect(s.updateProxy).toBe('')
  })
})

// V1：system 主题监听器永不注册。load() 先 apply()，resolveTheme('system') 经 getMedia()
// 已把模块级 mediaQuery 赋值；ensureSystemListener() 第一行 `if (mediaQuery) return` 把"已缓存"
// 误当"已注册"，change 监听从未挂上。既有测试用 matchMedia:()=>null 桩绕过了这条路径，
// 所以这里必须给一个**真实形状**的 MediaQueryList（含 addEventListener）才能复现。
// 本用例放在文件末尾：此前所有用例的 matchMedia 桩都返回 null，getMedia() 不会缓存
// mediaQuery（恒 null），所以这里开始时模块级缓存必为 null，能真实走到注册路径。
describe('settings store system 主题监听（V1）', () => {
  it('load() 后 change 监听已注册；系统切浅色时 system 主题重新 apply；重复 load 不重复注册', async () => {
    const calls = []
    const attrs = []
    // 真实形状的 MediaQueryList：matches 可改，addEventListener 记录调用以便手动触发 change
    const mql = { matches: false, addEventListener: (type, fn) => calls.push({ type, fn }) }
    globalThis.window = { matchMedia: () => mql }
    globalThis.document = { documentElement: { setAttribute: (k, v) => attrs.push([k, v]), style: { setProperty() {} } } }
    setActivePinia(createPinia())
    const s = useSettingsStore()
    backend.settings = {} // 出厂默认 theme=system

    await s.load()
    // 监听必须真的挂上（修复前恒 0：mediaQuery 已被 apply 缓存，ensure 直接 return）
    expect(calls.length).toBe(1)
    expect(calls[0].type).toBe('change')
    // 初始 system + matches=false ⇒ dark
    expect(attrs.at(-1)).toEqual(['data-theme', 'dark'])

    // 系统切到浅色：触发 change，theme 仍是 system ⇒ 必须重新 apply 成 light
    mql.matches = true
    calls[0].fn()
    expect(attrs.at(-1)).toEqual(['data-theme', 'light'])

    // 重复 load 不得重复注册（幂等）
    await s.load()
    await s.load()
    expect(calls.length).toBe(1)
  })
})
