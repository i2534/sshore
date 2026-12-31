import { defineStore } from 'pinia'
import { GetSettings, SetSettings, SyncWindowBackground } from '../../wailsjs/go/app/App'

// —— 设置项选项（纯数据，便于单测） --------------------------------------------

export const THEMES = [
  { value: 'dark', label: '深色' },
  { value: 'light', label: '浅色' },
  { value: 'system', label: '跟随系统' },
]

export const FONT_SCALES = [
  { value: 0.9, label: '小' },
  { value: 1, label: '标准' },
  { value: 1.15, label: '大' },
]

// 英文字体：语义键 → 具体字体栈。空 value 表示系统默认。
export const LATIN_FONTS = [
  { value: '', label: '系统默认', stack: "-apple-system, BlinkMacSystemFont, 'Segoe UI', 'Roboto', 'Helvetica Neue', Arial" },
  { value: 'nunito', label: 'Nunito', stack: "'Nunito'" },
  { value: 'inter', label: 'Inter', stack: "'Inter'" },
  { value: 'roboto', label: 'Roboto', stack: "'Roboto'" },
  { value: 'segoe', label: 'Segoe UI', stack: "'Segoe UI'" },
  { value: 'helvetica', label: 'Helvetica Neue', stack: "'Helvetica Neue'" },
  { value: 'arial', label: 'Arial', stack: 'Arial' },
]

// 中文字体：语义键 → 具体字体栈。空 value 表示系统默认。
export const CJK_FONTS = [
  { value: '', label: '系统默认', stack: "'PingFang SC', 'Microsoft YaHei', 'Noto Sans SC', 'Microsoft JhengHei', 'WenQuanYi Micro Hei'" },
  { value: 'yahei', label: '微软雅黑', stack: "'Microsoft YaHei'" },
  { value: 'pingfang', label: '苹方', stack: "'PingFang SC'" },
  { value: 'noto', label: '思源黑体', stack: "'Noto Sans SC', 'Source Han Sans SC'" },
  { value: 'songti', label: '宋体', stack: "'SimSun', 'Songti SC'" },
  { value: 'kaiti', label: '楷体', stack: "'KaiTi', 'Kaiti SC'" },
]

function stackFor(list, value) {
  const it = list.find((f) => f.value === value)
  return it ? it.stack : list[0].stack
}

// 供应用/测试复用：把语义键映射为 CSS font-family 栈
export function latinStack(value) { return stackFor(LATIN_FONTS, value) }
export function cjkStack(value) { return stackFor(CJK_FONTS, value) }

// —— system 主题检测（模块级缓存，避免把 MediaQueryList 塞进响应式 store） ----
let mediaQuery = null
// 监听是否已注册必须用独立标志：load() 先 apply()，resolveTheme('system') 经 getMedia()
// 已把 mediaQuery 赋值，拿缓存当"已注册"会让 change 监听永不挂上（V1）。
let systemListenerRegistered = false

function getMedia() {
  if (!window.matchMedia) return null
  if (!mediaQuery) mediaQuery = window.matchMedia('(prefers-color-scheme: light)')
  return mediaQuery
}

function resolveTheme(theme) {
  if (theme !== 'system') return theme === 'light' ? 'light' : 'dark'
  const m = getMedia()
  return m ? (m.matches ? 'light' : 'dark') : 'dark'
}

// 同步原生窗口背景色（浅色/深色）：尽力而为，失败静默（老 WebView 无此接口）。
function syncWindowBg(theme) {
  try { SyncWindowBackground(theme).catch(() => {}) } catch (e) { /* 静默 */ }
}

// 保存串行化：SetSettings 是整结构覆盖，若两次 save() 并发（用户快速连点设置项），
// 较早发出的请求可能晚到并把较新的值覆盖回旧快照。这里用 Promise 链保证「后一次调用一定在
// 前一次完成后才发出」，且 payload 在执行时读取，最后落盘的必是最新状态。
let saveChain = Promise.resolve()
function enqueueSave(fn) {
  const run = saveChain.then(fn, fn)
  saveChain = run.catch(() => {})
  return run
}

// —— Pinia store -------------------------------------------------------------

export const useSettingsStore = defineStore('settings', {
  state: () => ({
    theme: 'system',
    fontScale: 1,
    latinFont: '',
    cjkFont: '',
    autoStartOnLaunch: true,
    autoReconnectDefault: true,
    sftpTransport: '',
    // 更新设置（Task 15 / spec §6）：缺省 auto=true、12h、空跳过、空源。
    updateCheckAuto: true,
    updateCheckIntervalHours: 12,
    updateSkippedVersion: '',
    updateSource: '',
    updateProxy: '',
    loaded: false,
  }),
  actions: {
    // 从后端读取设置并应用到根节点；主题为 system 时监听系统深浅色切换。
    async load() {
      const s = await GetSettings()
      this.theme = s.theme || 'system'
      this.fontScale = Number(s.font_scale) > 0 ? Number(s.font_scale) : 1
      this.latinFont = s.latin_font || ''
      this.cjkFont = s.cjk_font || ''
      this.autoStartOnLaunch = s.auto_start_on_launch !== false
      this.autoReconnectDefault = s.auto_reconnect_default !== false
      this.sftpTransport = s.sftp_transport || ''
      // 更新设置：缺失键按默认；显式 false / 0 必须原样保留（0 = 关闭轮询）。
      this.updateCheckAuto = s.update_check_auto !== false
      this.updateCheckIntervalHours = Number.isFinite(Number(s.update_check_interval_hours)) ? Number(s.update_check_interval_hours) : 12
      this.updateSkippedVersion = s.update_skipped_version || ''
      this.updateSource = s.update_source || ''
      this.updateProxy = s.update_proxy || ''
      this.loaded = true
      this.apply()
      this.ensureSystemListener()
    },
    async save() {
      return enqueueSave(async () => {
        await SetSettings({
          theme: this.theme,
          font_scale: this.fontScale,
          latin_font: this.latinFont,
          cjk_font: this.cjkFont,
          auto_start_on_launch: this.autoStartOnLaunch,
          auto_reconnect_default: this.autoReconnectDefault,
          sftp_transport: this.sftpTransport,
          // 显式字段清单必须齐全：SetSettings 是整结构覆盖，漏字段会把后端值清零（spec §6 跳过双写修复）。
          update_check_auto: this.updateCheckAuto,
          update_check_interval_hours: this.updateCheckIntervalHours,
          update_skipped_version: this.updateSkippedVersion,
          update_source: this.updateSource,
          update_proxy: this.updateProxy,
        })
      })
    },
    // 「恢复默认」：把更新区 4 个字段复位为出厂默认（auto=true / 12h / 空跳过 / 空源）。
    resetUpdateSettings() {
      this.updateCheckAuto = true
      this.updateCheckIntervalHours = 12
      this.updateSkippedVersion = ''
      this.updateSource = ''
      this.updateProxy = ''
    },
    // 把当前状态写到根节点（data-theme / --ui-scale / --font-latin / --font-cjk）
    apply() {
      document.documentElement.setAttribute('data-theme', resolveTheme(this.theme))
      document.documentElement.style.setProperty('--ui-scale', String(this.fontScale))
      document.documentElement.style.setProperty('--font-latin', latinStack(this.latinFont))
      document.documentElement.style.setProperty('--font-cjk', cjkStack(this.cjkFont))
      syncWindowBg(resolveTheme(this.theme))
    },
    // 仅在 theme 为 system 时关注系统深浅色变化（监听器幂等注册一次）
    ensureSystemListener() {
      // 幂等判据用独立标志，绝不能用 mediaQuery 缓存：apply() 已先把它赋值（V1）。
      if (systemListenerRegistered) return
      const m = getMedia()
      if (!m) return
      systemListenerRegistered = true
      m.addEventListener('change', () => {
        if (this.theme === 'system') this.apply()
      })
    },
  },
})
