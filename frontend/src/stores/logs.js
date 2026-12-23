import { defineStore } from 'pinia'

export const useLogStore = defineStore('logs', {
  state: () => ({
    logs: [],
    // 单调递增序号（M18）：满 cap 后 length 恒定，靠 seq/最新条目引用触发滚动与 Tab 切换
    seq: 0,
    cap: 1000,
    filterSource: '',
    filterLevel: '',
    // 每个视图独立的过滤状态（forward/sync/sftp），不再用一个全局 filterSource 串台。
    // 无 scope 的旧调用（RuleCard 单测 / 旧组件）继续走上面的 filterSource/filterLevel。
    filters: {},
  }),
  getters: {
    filtered(state) {
      let out = state.logs
      if (state.filterSource) out = out.filter(l => l.source_id === state.filterSource)
      if (state.filterLevel) out = out.filter(l => l.level === state.filterLevel)
      return out
    },
    sourceFor: (state) => (scope) => {
      if (!scope) return state.filterSource
      return (state.filters[scope] && state.filters[scope].source) || ''
    },
    levelFor: (state) => (scope) => {
      if (!scope) return state.filterLevel
      return (state.filters[scope] && state.filters[scope].level) || ''
    },
  },
  actions: {
    add(evt) {
      this.seq++
      this.logs.push(evt)
      if (this.logs.length > this.cap) this.logs.splice(0, this.logs.length - this.cap)
    },
    clear() { this.seq++; this.logs = [] },
    setFilterSource(scope, source) {
      const value = source == null ? '' : String(source)
      if (!scope) { this.filterSource = value; return }
      this.filters = { ...this.filters, [scope]: { ...(this.filters[scope] || { level: '' }), source: value } }
    },
    setFilterLevel(scope, level) {
      const value = level == null ? '' : String(level)
      if (!scope) { this.filterLevel = value; return }
      this.filters = { ...this.filters, [scope]: { ...(this.filters[scope] || { source: '' }), level: value } }
    },
    toggleFilterSource(scope, id) {
      const cur = this.sourceFor(scope)
      this.setFilterSource(scope, cur === id ? '' : id)
    },
  },
})
