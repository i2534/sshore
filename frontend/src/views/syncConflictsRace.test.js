// V5：openConflicts 先写 conflictsFor 再 await SyncRuleConflicts(rule.id)，无序号守卫。
// A 的响应晚于 B 返回时，conflicts 被 A 覆盖而标题仍是 B ⇒ 裁决发到错误规则。
// 仓库其它视图已有同款 seq 守卫（SftpView remoteSeq/localSeq）。这里用可控 promise 模拟乱序返回，
// 通过 sfcHarness 最小挂载真实执行 openConflicts，断言最终 conflicts 属于最后打开的规则。
import { describe, it, expect, beforeEach, vi } from 'vitest'
import { setActivePinia, createPinia } from 'pinia'
import { ref, computed } from 'vue'
import { runSetup } from './sfcHarness'
import { useLogStore } from '../stores/logs'
import { useSettingsStore } from '../stores/settings'
import { useHostsStore } from '../stores/hosts'
import { useConfirmDialog } from '../composables/useConfirmDialog'
import {
  newSyncRuleForm, syncRuleToForm, formToSyncRule, validateSyncRuleForm,
  statsOf, ruleLabel, canMirrorDelete, mirrorDeleteHint, shouldRefresh,
  dialogErrorText, shouldSubscribe,
} from '../utils/sync'
import * as App from '../../wailsjs/go/main/App'

vi.mock('../../wailsjs/go/main/App', () => ({
  ListSyncRules: vi.fn(async () => []),
  CreateSyncRule: vi.fn(async () => {}),
  UpdateSyncRule: vi.fn(async () => {}),
  DeleteSyncRule: vi.fn(async () => {}),
  SyncRuleStates: vi.fn(async () => ({})),
  SyncRuleStats: vi.fn(async () => ({})),
  SyncRuleConflicts: vi.fn(async () => []),
  ResolveSyncConflict: vi.fn(async () => {}),
  ConfirmSyncRuleDeletes: vi.fn(async () => {}),
  ListHosts: vi.fn(async () => []),
  PickLocalDir: vi.fn(async () => ''),
  GetSettings: vi.fn(async () => ({})),
  SetSettings: vi.fn(async () => {}),
  SyncWindowBackground: vi.fn(async () => {}),
}))

describe('SyncView 冲突对话框乱序响应（V5）', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    App.SyncRuleConflicts.mockReset()
  })

  it('A 晚于 B 返回时，过期响应被丢弃，conflicts 仍属于最后打开的 B', async () => {
    let resolveA, resolveB
    App.SyncRuleConflicts.mockImplementation((id) => {
      if (id === 'A') return new Promise((r) => { resolveA = r })
      if (id === 'B') return new Promise((r) => { resolveB = r })
      return Promise.resolve([])
    })
    const hooks = { activated: [], deactivated: [], unmounted: [] }
    const { openConflicts, conflicts, conflictsFor } = runSetup(new URL('./SyncView.vue', import.meta.url), {
      ref, computed,
      onActivated: (fn) => hooks.activated.push(fn),
      onDeactivated: (fn) => hooks.deactivated.push(fn),
      onUnmounted: (fn) => hooks.unmounted.push(fn),
      ...App,
      useLogStore, useSettingsStore, useHostsStore, useConfirmDialog,
      newSyncRuleForm, syncRuleToForm, formToSyncRule, validateSyncRuleForm,
      statsOf, ruleLabel, canMirrorDelete, mirrorDeleteHint, shouldRefresh,
      dialogErrorText, shouldSubscribe,
    }, ['openConflicts', 'conflicts', 'conflictsFor'])

    // 先打开 A，再打开 B（标题/conflictsFor 立刻变成 B）
    const pA = openConflicts({ id: 'A', name: '规则A' })
    const pB = openConflicts({ id: 'B', name: '规则B' })
    // B 的响应先回
    resolveB([{ rel_path: 'b.txt' }])
    await pB
    // A 的响应晚回（乱序）：不得覆盖 B
    resolveA([{ rel_path: 'a.txt' }])
    await pA

    expect(conflictsFor.value.id).toBe('B')
    expect(conflicts.value.length).toBe(1)
    expect(conflicts.value[0].rel_path).toBe('b.txt')
  })
})

function mountSync(expose) {
  const hooks = { activated: [], deactivated: [], unmounted: [] }
  return runSetup(new URL('./SyncView.vue', import.meta.url), {
    ref, computed,
    onActivated: (fn) => hooks.activated.push(fn),
    onDeactivated: (fn) => hooks.deactivated.push(fn),
    onUnmounted: (fn) => hooks.unmounted.push(fn),
    ...App,
    useLogStore, useSettingsStore, useHostsStore, useConfirmDialog,
    newSyncRuleForm, syncRuleToForm, formToSyncRule, validateSyncRuleForm,
    statsOf, ruleLabel, canMirrorDelete, mirrorDeleteHint, shouldRefresh,
    dialogErrorText, shouldSubscribe,
  }, expose)
}

describe('SyncView 批量裁决快照 / 单条 busy / refetch 序号守卫', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.clearAllMocks()
    App.ListSyncRules.mockResolvedValue([])
    App.SyncRuleStates.mockResolvedValue({})
    App.SyncRuleStats.mockResolvedValue({})
    App.ResolveSyncConflict.mockResolvedValue(undefined)
    App.SyncRuleConflicts.mockResolvedValue([])
  })

  it('resolveAll 捕获 ruleId 与路径副本：循环中切到新规则时，旧路径绝不会打到新规则', async () => {
    App.SyncRuleConflicts.mockImplementation(async (id) => (id === 'A' ? [{ rel_path: 'a1' }, { rel_path: 'a2' }] : []))
    const v = mountSync(['openConflicts', 'resolveAll', 'conflictsFor', 'conflicts', 'conflictsVisible', 'resolveBusy'])
    await v.openConflicts({ id: 'A', name: '规则A' })
    App.ResolveSyncConflict.mockImplementation(async (ruleId, rel) => {
      // 第一条裁决在飞时用户切到了规则 B
      if (ruleId === 'A' && rel === 'a1') {
        v.conflictsFor.value = { id: 'B', name: '规则B' }
        v.conflicts.value = [{ rel_path: 'b1' }]
      }
    })
    await v.resolveAll('keep_local')
    expect(App.ResolveSyncConflict.mock.calls).toEqual([['A', 'a1', 'keep_local']])
    expect(App.ResolveSyncConflict.mock.calls.some(([id]) => id === 'B')).toBe(false)
    expect(v.resolveBusy.value).toBe(false)
  })

  it('resolveAll 使用路径副本：循环中 conflicts 被替换也不改变本批目标', async () => {
    App.SyncRuleConflicts.mockImplementation(async (id) => (id === 'A' ? [{ rel_path: 'a1' }, { rel_path: 'a2' }] : [{ rel_path: 'b1' }]))
    const v = mountSync(['openConflicts', 'resolveAll', 'conflictsFor', 'conflicts', 'conflictsVisible'])
    await v.openConflicts({ id: 'A', name: '规则A' })
    App.ResolveSyncConflict.mockImplementation(async (ruleId, rel) => {
      if (rel === 'a1') v.conflicts.value = [{ rel_path: 'changed' }]
    })
    await v.resolveAll('use_remote')
    expect(App.ResolveSyncConflict.mock.calls).toEqual([
      ['A', 'a1', 'use_remote'],
      ['A', 'a2', 'use_remote'],
    ])
  })

  it('关闭对话框后批量中止剩余项：不再向旧规则发后续 IPC', async () => {
    App.SyncRuleConflicts.mockResolvedValueOnce([{ rel_path: 'a1' }, { rel_path: 'a2' }])
    const v = mountSync(['openConflicts', 'resolveAll', 'conflictsVisible'])
    await v.openConflicts({ id: 'A', name: '规则A' })
    App.ResolveSyncConflict.mockImplementation(async () => { v.conflictsVisible.value = false })
    await v.resolveAll('keep_local')
    expect(App.ResolveSyncConflict).toHaveBeenCalledTimes(1)
  })

  it('单条裁决 busy 防并发：在飞期间再次点击/批量都被忽略，结束后复位', async () => {
    App.SyncRuleConflicts.mockResolvedValueOnce([{ rel_path: 'a1' }, { rel_path: 'a2' }])
    const v = mountSync(['openConflicts', 'resolveOne', 'resolveAll', 'conflictsFor', 'conflicts', 'resolveBusy'])
    await v.openConflicts({ id: 'A', name: '规则A' })
    let release
    App.ResolveSyncConflict.mockImplementationOnce(() => new Promise((r) => { release = r }))
    const p1 = v.resolveOne({ rel: 'a1', action: 'keep_local' })
    await Promise.resolve()
    expect(v.resolveBusy.value).toBe(true)
    // 并发第二发单条 + 批量：均被 busy 拒绝
    const p2 = v.resolveOne({ rel: 'a2', action: 'keep_local' })
    const p3 = v.resolveAll('keep_local')
    await Promise.resolve()
    expect(App.ResolveSyncConflict).toHaveBeenCalledTimes(1)
    release()
    await Promise.all([p1, p2, p3])
    expect(App.ResolveSyncConflict).toHaveBeenCalledTimes(1)
    expect(v.resolveBusy.value).toBe(false)
    // 复位后可正常再裁一条
    await v.resolveOne({ rel: 'a2', action: 'keep_local' })
    expect(App.ResolveSyncConflict).toHaveBeenCalledTimes(2)
  })

  it('refetch 序号守卫：切到 B 后 A 的迟到重取响应不得覆盖 B 的冲突列表', async () => {
    let releaseA
    App.SyncRuleConflicts.mockImplementation((id) => {
      if (id === 'A') return new Promise((r) => { releaseA = r })
      if (id === 'B') return Promise.resolve([{ rel_path: 'b1' }])
      return Promise.resolve([])
    })
    const v = mountSync(['openConflicts', 'refetchConflicts', 'conflictsFor', 'conflicts', 'conflictsVisible'])
    // 模拟当前正在看 A 且已有一条旧 refetch 发出（A 的响应挂起）
    v.conflictsFor.value = { id: 'A', name: '规则A' }
    v.conflictsVisible.value = true
    v.conflicts.value = [{ rel_path: 'a1' }]
    const lateA = v.refetchConflicts('A')
    await Promise.resolve()
    // 用户切到 B，B 的列表先返回
    await v.openConflicts({ id: 'B', name: '规则B' })
    expect(v.conflicts.value).toEqual([{ rel_path: 'b1' }])
    // A 的旧重取晚到：必须丢弃
    releaseA([{ rel_path: 'a-old' }])
    await lateA
    expect(v.conflictsFor.value.id).toBe('B')
    expect(v.conflicts.value).toEqual([{ rel_path: 'b1' }])
  })

  it('单条裁决在飞时切换规则：旧规则失败不回写到新规则对话框，也不触发旧 refetch 覆盖新列表', async () => {
    App.SyncRuleConflicts.mockImplementation(async (id) => (id === 'B' ? [{ rel_path: 'b1' }] : []))
    const v = mountSync(['openConflicts', 'resolveOne', 'conflictsFor', 'conflicts', 'conflictsVisible', 'conflictsError'])
    v.conflictsFor.value = { id: 'A', name: '规则A' }
    v.conflictsVisible.value = true
    v.conflicts.value = [{ rel_path: 'a1' }]
    let reject
    App.ResolveSyncConflict.mockImplementationOnce(() => new Promise((_, rej) => { reject = rej }))
    const p = v.resolveOne({ rel: 'a1', action: 'keep_local' })
    await Promise.resolve()
    // 期间切换到 B 并拿到 B 的列表
    await v.openConflicts({ id: 'B', name: '规则B' })
    reject(new Error('冲突已不存在'))
    await p
    expect(v.conflictsError.value).toBe('')
    expect(v.conflicts.value).toEqual([{ rel_path: 'b1' }])
  })
})
