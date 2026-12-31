// 轻量级安全 Markdown 渲染器（用于设置页「更新说明」）：
// 1. 先完整转义 HTML 特殊字符，杜绝任何原始标签 / XSS 注入；
// 2. 支持标题、无序/有序列表、引用块、围栏代码块、行内代码、加粗、安全链接与裸 URL。

function escapeHtml(s) {
  return String(s == null ? '' : s)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;')
}

function renderInline(escaped) {
  const codeSpans = []
  let s = escaped.replace(/`([^`\n]+)`/g, (_, code) => {
    const idx = codeSpans.length
    codeSpans.push(`<code>${code}</code>`)
    return `\x00CODE${idx}\x00`
  })

  // Markdown 链接 [label](url)：仅允许 http:// / https:// 协议
  const links = []
  s = s.replace(/\[([^\]]+)\]\((https?:\/\/[^\s)]+)\)/g, (_, label, url) => {
    const idx = links.length
    links.push(`<a href="${url}" target="_blank" rel="noopener">${label}</a>`)
    return `\x00LINK${idx}\x00`
  })

  // 裸 URL（避开已替换的链接占位符）
  s = s.replace(/(https?:\/\/[^\s<]+)/g, (url) => {
    const clean = url.replace(/[.,;:!?)]+$/, '')
    const tail = url.slice(clean.length)
    const idx = links.length
    links.push(`<a href="${clean}" target="_blank" rel="noopener">${clean}</a>`)
    return `\x00LINK${idx}\x00${tail}`
  })

  // 加粗 **text**
  s = s.replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>')

  s = s.replace(/\x00LINK(\d+)\x00/g, (_, i) => links[Number(i)])
  s = s.replace(/\x00CODE(\d+)\x00/g, (_, i) => codeSpans[Number(i)])
  return s
}

export function renderMarkdown(src) {
  const raw = String(src == null ? '' : src).replace(/\r\n/g, '\n')
  if (!raw.trim()) return ''

  const lines = raw.split('\n')
  const out = []
  let i = 0

  while (i < lines.length) {
    const line = lines[i]

    // 围栏代码块 ```
    if (/^\s*```/.test(line)) {
      i++
      const buf = []
      while (i < lines.length && !/^\s*```/.test(lines[i])) {
        buf.push(escapeHtml(lines[i]))
        i++
      }
      if (i < lines.length) i++
      out.push(`<pre><code>${buf.join('\n')}</code></pre>`)
      continue
    }

    // 空行跳过
    if (!line.trim()) {
      i++
      continue
    }

    // 标题 #..#### -> h4 / h5（放在设置页折叠区内保持克制字号）
    const hm = line.match(/^(#{1,4})\s+(.+)$/)
    if (hm) {
      const tag = hm[1].length <= 2 ? 'h4' : 'h5'
      out.push(`<${tag}>${renderInline(escapeHtml(hm[2].trim()))}</${tag}>`)
      i++
      continue
    }

    // 引用块 > ...
    if (/^>\s?/.test(line)) {
      const buf = []
      while (i < lines.length && /^>\s?/.test(lines[i])) {
        buf.push(renderInline(escapeHtml(lines[i].replace(/^>\s?/, ''))))
        i++
      }
      out.push(`<blockquote>${buf.join('<br>')}</blockquote>`)
      continue
    }

    // 无序列表 - / *
    if (/^\s*[-*]\s+/.test(line)) {
      const items = []
      while (i < lines.length && /^\s*[-*]\s+/.test(lines[i])) {
        const text = lines[i].replace(/^\s*[-*]\s+/, '')
        items.push(`<li>${renderInline(escapeHtml(text))}</li>`)
        i++
      }
      out.push(`<ul>${items.join('')}</ul>`)
      continue
    }

    // 有序列表 1. 2. ...
    if (/^\s*\d+\.\s+/.test(line)) {
      const items = []
      while (i < lines.length && /^\s*\d+\.\s+/.test(lines[i])) {
        const text = lines[i].replace(/^\s*\d+\.\s+/, '')
        items.push(`<li>${renderInline(escapeHtml(text))}</li>`)
        i++
      }
      out.push(`<ol>${items.join('')}</ol>`)
      continue
    }

    // 普通段落（连续非特殊行合并）
    const buf = []
    while (
      i < lines.length &&
      lines[i].trim() &&
      !/^\s*```/.test(lines[i]) &&
      !/^(#{1,4})\s+/.test(lines[i]) &&
      !/^>\s?/.test(lines[i]) &&
      !/^\s*[-*]\s+/.test(lines[i]) &&
      !/^\s*\d+\.\s+/.test(lines[i])
    ) {
      buf.push(renderInline(escapeHtml(lines[i].trim())))
      i++
    }
    out.push(`<p>${buf.join('<br>')}</p>`)
  }

  return out.join('')
}
