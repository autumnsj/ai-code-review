import React from 'react'

const FONT_COLORS: Record<string, string> = {
  info: '#1677ff',
  comment: '#d48806',
  warning: '#cf1322',
}

function isSafeHref(url: string): boolean {
  const u = url.trim()
  return u.startsWith('http://') || u.startsWith('https://') || u.startsWith('/')
}

// 轻量安全行内 Markdown 渲染：支持 **粗体**、`代码`、[文字](url)、<font color="info|comment|warning">...</font>。
function renderInline(text: string, keyPrefix: string): React.ReactNode[] {
  const nodes: React.ReactNode[] = []
  const pattern = /(\*\*[^*]+\*\*|`[^`]+`|\[[^\]]+\]\([^)\s]+\)|<font color="(info|comment|warning)">[\s\S]*?<\/font>)/g
  let lastIndex = 0
  let match: RegExpExecArray | null
  let idx = 0

  while ((match = pattern.exec(text)) !== null) {
    if (match.index > lastIndex) {
      nodes.push(text.slice(lastIndex, match.index))
    }
    const token = match[0]
    const k = `${keyPrefix}-${idx++}`
    if (token.startsWith('**') && token.endsWith('**')) {
      nodes.push(<strong key={k}>{renderInline(token.slice(2, -2), k)}</strong>)
    } else if (token.startsWith('`') && token.endsWith('`')) {
      nodes.push(
        <code
          key={k}
          style={{
            background: '#f5f5f5',
            borderRadius: 3,
            padding: '1px 5px',
            fontSize: '0.9em',
            fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace',
          }}
        >
          {token.slice(1, -1)}
        </code>,
      )
    } else if (token.startsWith('[')) {
      const linkMatch = /^\[([^\]]+)\]\(([^)\s]+)\)$/.exec(token)
      if (linkMatch && isSafeHref(linkMatch[2])) {
        nodes.push(
          <a key={k} href={linkMatch[2]} target="_blank" rel="noopener noreferrer">
            {linkMatch[1]}
          </a>,
        )
      } else {
        nodes.push(token)
      }
    } else if (token.startsWith('<font ')) {
      const fontMatch = /^<font color="(info|comment|warning)">([\s\S]*?)<\/font>$/.exec(token)
      if (fontMatch) {
        nodes.push(
          <span key={k} style={{ color: FONT_COLORS[fontMatch[1]] || 'inherit' }}>
            {renderInline(fontMatch[2], k)}
          </span>,
        )
      } else {
        nodes.push(token)
      }
    } else {
      nodes.push(token)
    }
    lastIndex = pattern.lastIndex
  }

  if (lastIndex < text.length) {
    nodes.push(text.slice(lastIndex))
  }
  return nodes
}

export default function MarkdownView({ content }: { content: string }) {
  const lines = (content || '').replace(/\r\n/g, '\n').split('\n')
  const blocks: React.ReactNode[] = []
  let i = 0

  while (i < lines.length) {
    const raw = lines[i]
    const trimmed = raw.trim()

    if (!trimmed) {
      i++
      continue
    }

    if (/^-{3,}$/.test(trimmed)) {
      blocks.push(<hr key={`hr-${i}`} style={{ border: 0, borderTop: '1px solid #f0f0f0', margin: '16px 0' }} />)
      i++
      continue
    }

    if (trimmed.startsWith('### ')) {
      blocks.push(
        <h4 key={`h3-${i}`} style={{ margin: '16px 0 8px', fontSize: 15, fontWeight: 600 }}>
          {renderInline(trimmed.slice(4), `h3-${i}`)}
        </h4>,
      )
      i++
      continue
    }

    if (trimmed.startsWith('## ')) {
      blocks.push(
        <h3 key={`h2-${i}`} style={{ margin: '12px 0 8px', fontSize: 18, fontWeight: 600 }}>
          {renderInline(trimmed.slice(3), `h2-${i}`)}
        </h3>,
      )
      i++
      continue
    }

    if (trimmed.startsWith('>')) {
      const quoteLines: string[] = []
      const startIdx = i
      while (i < lines.length && lines[i].trim().startsWith('>')) {
        quoteLines.push(lines[i].trim().replace(/^>\s?/, ''))
        i++
      }
      blocks.push(
        <blockquote
          key={`bq-${startIdx}`}
          style={{
            margin: '8px 0 12px',
            padding: '8px 12px',
            borderLeft: '3px solid #1677ff',
            background: '#f7f9fc',
            borderRadius: '0 4px 4px 0',
            lineHeight: 1.7,
          }}
        >
          {quoteLines.map((ql, qi) => (
            <div key={qi}>{renderInline(ql, `bq-${startIdx}-${qi}`)}</div>
          ))}
        </blockquote>,
      )
      continue
    }

    if (trimmed.startsWith('- ')) {
      const items: string[] = []
      const startIdx = i
      while (i < lines.length && lines[i].trim().startsWith('- ')) {
        items.push(lines[i].trim().slice(2))
        i++
      }
      blocks.push(
        <ul key={`ul-${startIdx}`} style={{ margin: '6px 0 12px', paddingLeft: 20, lineHeight: 1.75 }}>
          {items.map((it, ii) => (
            <li key={ii} style={{ marginBottom: 4 }}>
              {renderInline(it, `ul-${startIdx}-${ii}`)}
            </li>
          ))}
        </ul>,
      )
      continue
    }

    blocks.push(
      <p key={`p-${i}`} style={{ margin: '6px 0', lineHeight: 1.75 }}>
        {renderInline(trimmed, `p-${i}`)}
      </p>,
    )
    i++
  }

  return <div style={{ wordBreak: 'break-word', fontSize: 14, color: 'rgba(0,0,0,0.88)' }}>{blocks}</div>
}
