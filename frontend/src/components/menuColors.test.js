import { describe, it, expect } from 'vitest'
import { readFileSync } from 'node:fs'

const read = (p) => readFileSync(new URL(p, import.meta.url), 'utf8')
const css = read('../style.css')

describe('N2 右键菜单语义色', () => {
  it('深浅两套主题都定义菜单语义 token 且底色互不相同', () => {
    const dark = css.slice(0, css.indexOf(':root[data-theme="light"]'))
    const light = css.slice(css.indexOf(':root[data-theme="light"]'))
    for (const tok of ['--menu-panel', '--menu-item-transfer', '--menu-item-edit', '--menu-item-danger', '--menu-item-normal', '--menu-item-transfer-hover', '--menu-item-danger-hover', '--menu-item-disabled']) {
      expect(dark, tok).toContain(tok + ':')
      expect(light, tok).toContain(tok + ':')
    }
    expect(dark).toContain('--menu-item-transfer: #1d4d7a')
    expect(light).toContain('--menu-item-transfer: #dbeafe')
  })
  it('ContextMenu 用语义 token、圆角与项间距，禁用态不亮起', () => {
    const src = read('./ContextMenu.vue')
    expect(src).toContain('var(--menu-panel)')
    expect(src).toContain('.mi-transfer')
    expect(src).toContain('.mi-danger')
    expect(src).toContain('border-radius: 5px')
    expect(src).toContain('gap: 4px')
    expect(src).toMatch(/button:disabled:hover\)\s*\{[^}]*var\(--menu-item-disabled\)/)
  })
  it('子菜单同步使用编辑类语义色与禁用态 token', () => {
    const src = read('./MenuSubmenu.vue')
    expect(src).toContain('var(--menu-item-edit)')
    expect(src).toContain('var(--menu-panel)')
    expect(src).toMatch(/button:disabled:hover\s*\{[^}]*var\(--menu-item-disabled\)/)
  })
  it('SftpView 菜单按钮按类别标注 mi-* 类', () => {
    const sftp = read('../views/SftpView.vue')
    expect(sftp).toContain('class="mi-transfer"')
    expect(sftp).toContain('class="mi-edit"')
    expect(sftp).toContain('class="mi-danger"')
    expect(sftp).toContain('class="mi-normal"')
    expect(sftp).toContain('class="sep mi-normal"')
  })
})
