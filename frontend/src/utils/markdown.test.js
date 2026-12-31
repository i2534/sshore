import { describe, it, expect } from 'vitest'
import { renderMarkdown } from './markdown'

describe('renderMarkdown', () => {
  it('空输入返回空串', () => {
    expect(renderMarkdown('')).toBe('')
    expect(renderMarkdown('   \n  ')).toBe('')
    expect(renderMarkdown(null)).toBe('')
  })

  it('渲染标题、段落、加粗、行内代码', () => {
    const md = '### 修复内容\n\n修复 **确认弹窗** 返回 `""` 的问题。'
    const html = renderMarkdown(md)
    expect(html).toContain('<h5>修复内容</h5>')
    expect(html).toContain('<p>修复 <strong>确认弹窗</strong> 返回 <code>&quot;&quot;</code> 的问题。</p>')
  })

  it('渲染无序列表、有序列表与引用块', () => {
    const md = '- 条目一\n- 条目二\n\n1. 步骤一\n2. 步骤二\n\n> 升级提示'
    const html = renderMarkdown(md)
    expect(html).toContain('<ul><li>条目一</li><li>条目二</li></ul>')
    expect(html).toContain('<ol><li>步骤一</li><li>步骤二</li></ol>')
    expect(html).toContain('<blockquote>升级提示</blockquote>')
  })

  it('渲染围栏代码块', () => {
    const md = '```\n<tag> & "val"\n```'
    const html = renderMarkdown(md)
    expect(html).toBe('<pre><code>&lt;tag&gt; &amp; &quot;val&quot;</code></pre>')
  })

  it('渲染安全链接与裸 URL', () => {
    const md = '详见 [发布页](https://github.com/i2534/sshore) 或 https://example.com/a.'
    const html = renderMarkdown(md)
    expect(html).toContain('<a href="https://github.com/i2534/sshore" target="_blank" rel="noopener">发布页</a>')
    expect(html).toContain('<a href="https://example.com/a" target="_blank" rel="noopener">https://example.com/a</a>.')
  })

  it('转义原始 HTML 与 javascript: 链接，防止 XSS', () => {
    const md = '<script>alert(1)</script> [点我](javascript:alert(2))'
    const html = renderMarkdown(md)
    expect(html).not.toContain('<script>')
    expect(html).toContain('&lt;script&gt;alert(1)&lt;/script&gt;')
    expect(html).not.toContain('href="javascript:')
  })
})
