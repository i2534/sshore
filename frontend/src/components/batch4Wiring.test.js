import { describe, it, expect } from 'vitest'
import { readFileSync } from 'node:fs'

const read = (p) => readFileSync(new URL(p, import.meta.url), 'utf8')
const sftp = read('../views/SftpView.vue')
const sftpTransfers = read('../composables/useSftpTransfers.js')
const settings = read('./SettingsDialog.vue')
const search = read('./SearchOverlay.vue')
const pane = read('./FilePane.vue')
const fwd = read('../views/ForwardView.vue')
const upd = read('./UpdateSection.vue')

describe('H12 设置弹窗焦点与快捷键穿透', () => {
  it('overlay 有 tabindex=-1、@keydown.stop，打开时聚焦', () => {
    expect(settings).toContain('ref="overlayRef"')
    expect(settings).toContain('tabindex="-1"')
    expect(settings).toContain('@keydown.stop')
    expect(settings).toContain('overlayRef.value.focus()')
  })
  it('SftpView onKeydown 检查 .ui-overlay', () => {
    const fn = sftp.match(/function onKeydown\(ev\)\s*\{([\s\S]*?)\n\}/)[1]
    expect(fn).toContain("document.querySelector('.ui-overlay')")
  })
})

describe('H13 askConflict 结算挂起 Promise', () => {
  it('覆写前结算旧 resolve，confirm/cancel 先清 resolve 再调用', () => {
    expect(sftpTransfers).toContain('if (conflict.resolve) { const prev = conflict.resolve; conflict.resolve = null; prev(null) }')
    expect(sftpTransfers).toMatch(/const resolve = conflict\.resolve\s+conflict\.resolve = null\s+if \(resolve\) resolve\(policy\)/)
    expect(sftpTransfers).toMatch(/const resolve = conflict\.resolve\s+conflict\.resolve = null\s+if \(resolve\) resolve\(null\)/)
  })
})

describe('H14/M19 SearchOverlay', () => {
  it('仅 remote 时 emit failed', () => {
    expect(search).toContain("if (props.scope === 'remote') emit('failed', e)")
  })
  it('cancel 与关闭分支都递增 seq', () => {
    const cancel = search.match(/function cancel\(\)\s*\{([\s\S]*?)\n\}/)[1]
    expect(cancel).toContain('seq++')
    const closeBranch = search.slice(search.indexOf('} else {', search.indexOf('watch(() => props.visible')))
    expect(closeBranch).toContain('seq++')
  })
})

describe('M20/L1 FilePane', () => {
  it('失焦、Escape、外部 mousedown 都关闭批量菜单', () => {
    expect(pane.match(/function onPaneFocusOut\(e\)\s*\{([\s\S]*?)\n\}/)[1]).toContain('menuOpen.value = false')
    expect(pane.match(/function onPaneKeydown\(e\)\s*\{([^}]*)\}/)[1]).toContain('menuOpen.value = false')
    expect(pane.match(/function onPaneMouseDown\(e\)\s*\{([\s\S]*?)\n\}/)[1]).toContain('menuOpen.value = false')
  })
  it('过滤高亮分支保留图标前缀', () => {
    expect(pane).toContain(":name=\"it.isDir ? 'folder' : 'file'\"")
    const hitBranch = pane.slice(pane.indexOf('v-if="hit(it.name)"'))
    expect(hitBranch.slice(0, 200)).toContain('<AppIcon')
    expect(hitBranch.slice(0, 200)).toContain("'folder'")
  })
})

describe('M21/M23/M24 SftpView', () => {
  it('StatPaths 包 try/catch 且调用处 .catch', () => {
    expect(sftp).toContain('try { infos = await StatPaths(paths) } catch (e) { err(e); return }')
    expect(sftp).toContain('handleSystemDrop(pane, payload.paths).catch((e) => err(e))')
  })
  it('onMounted 在 loadHosts 后调用 syncConnection', () => {
    const body = sftp.match(/onMounted\(async \(\) => \{([\s\S]*?)\n\}\)/)[1]
    expect(body.indexOf('await loadHosts()')).toBeLessThan(body.indexOf('syncConnection()'))
  })
  it('cleanItem 有 cleaning 防抖标记且按钮禁用', () => {
    expect(sftpTransfers).toContain('rec.cleaning = true')
    expect(sftpTransfers).toContain('rec.cleaning = false')
    expect(read('./TransferQueue.vue')).toContain("(a === 'clean' && !!t.cleaning)")
  })
})

describe('M22 ForwardView', () => {
  it('刷新成功清 loadError，订阅移到 onActivated/onDeactivated', () => {
    expect(fwd).toContain("loadError.value = ''")
    expect(fwd).toContain('onActivated(() =>')
    expect(fwd).toContain('onDeactivated(() =>')
    expect(fwd).not.toMatch(/onMounted\(\(\) => \{\s*unsubLogs = logStore\.\$subscribe/)
  })
})

describe('M25 UpdateSection', () => {
  it('skip/clearSkip 的 settings.load 包 try/catch，卸载清理定时器', () => {
    expect((upd.match(/try \{ await settings\.load\(\); \} catch/g) || []).length).toBe(2)
    expect(upd).toContain('commit.cancel')
    expect(upd).toContain('onUnmounted(() => { if (commitSource.cancel) commitSource.cancel(); });')
  })
})
