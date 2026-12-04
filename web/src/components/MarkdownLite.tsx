import React from 'react'
import { CodeBlock } from './CodeBlock'
import { PathChip, isPotentialPath, linkifyPaths } from './PathChip'

/**
 * 轻量 Markdown 渲染器（无第三方依赖，保持 web 端 4 依赖基线）。
 *
 * 能力面（GFM 子集）：
 * - ```代码围栏```（含语言标记）
 * - ATX 标题 # ~ ###### ，以及 setext 标题（`===` / `---` 下划线式）
 * - GFM 表格（含对齐 `:--:`、`\|` 转义竖线、缺列补空、超列并入末列）
 * - 分隔线 `---` / `***` / `___`
 * - 无序列表（含任务列表 `- [ ]` / `- [x]`）与有序列表，**支持按缩进嵌套**
 * - `> 引用`
 * - 行内：**粗体** / *斜体* / ~~删除线~~ / `代码` / [文本](https://...)
 * - 行尾两空格或反斜杠的硬换行 → `<br />`
 *
 * ⚠️ 排版契约（与 web/src/index.css 的 .md 段配套，改这里前务必先读那段注释）：
 * - **间距、字号、行高一律由 .md 段的 CSS 决定**，本文件不写 my-* / text-[13px] 之类的
 *   工具类。原因：.md p { margin } 是简写（特异性 0,1,1），会整体覆盖 Tailwind 的
 *   my-*（0,1,0），两套并存时 tsx 里的类完全不生效，历史上正是「改了没效果 + 排版杂乱」的根源。
 * - 标题必须产出真实 h1~h6 语义标签，CSS 的 .md h2/.md h3 规则才会生效
 *   （历史 bug：全部渲染成 <div>，导致标题层级坍塌、字号无差异）。
 * - 表格必须产出真实 table/thead/tbody/th/td，外层包 .md-table-wrap 负责横向滚动
 *   （历史 bug：无表格分支，`| a | b |` 与 `|---|` 被 join(' ') 压成一大段纯文本）。
 * - 列表嵌套必须产出 li > ul/ol 的真实层级（历史 bug：所有缩进项被压平成同一级）。
 */

/** 行内标记的正则源。顺序敏感：code → link → 粗体 → 删除线 → 斜体。 */
const INLINE_SOURCE = [
  '(`[^`\\n]+`)', // 1 行内代码（原子，内部不再解析）
  '(\\[[^\\]\\n]*\\]\\([^)\\n]*\\))', // 2 链接 [text](url)
  '(\\*\\*[^*\\n]+\\*\\*)', // 3 粗体
  '(__[^_\\n]+__)', // 4 粗体（下划线式）
  '(~~[^~\\n]+~~)', // 5 删除线
  '(\\*[^*\\n]+\\*)', // 6 斜体
  '(_[^_\\n]+_)', // 7 斜体（下划线式）
].join('|')

/** 分隔线：--- / *** / ___（可含空格，至少 3 个） */
function isHr(line: string): boolean {
  return /^ {0,3}(?:(-\s*){3,}|(\*\s*){3,}|(_\s*){3,})$/.test(line)
}

/** 缩进宽度（tab 按 2 空格计，避免与空格混排时层级错乱）。 */
function indentOf(line: string): number {
  const lead = /^[ \t]*/.exec(line)?.[0] ?? ''
  let w = 0
  for (const ch of lead) w += ch === '\t' ? 2 : 1
  return w
}

const UL_RE = /^([ \t]*)[-*]\s+(.*)$/
const OL_RE = /^([ \t]*)(\d+)[.)]\s+(.*)$/

/** 按未转义竖线切分表格行，兼容 `|a|b|` 与 `a|b` 两种写法，并处理 `\|` 转义。 */
function splitRow(row: string): string[] {
  let s = row.trim()
  if (s.startsWith('|')) s = s.slice(1)
  // 末尾的 | 是收尾竖线；但 `\|` 是转义，不能切
  if (s.endsWith('|') && !s.endsWith('\\|')) s = s.slice(0, -1)
  const cells: string[] = []
  let cur = ''
  for (let i = 0; i < s.length; i++) {
    const ch = s[i]
    if (ch === '\\' && s[i + 1] === '|') {
      cur += '|'
      i++
      continue
    }
    if (ch === '|') {
      cells.push(cur.trim())
      cur = ''
      continue
    }
    cur += ch
  }
  cells.push(cur.trim())
  return cells
}

type Align = 'left' | 'right' | 'center' | null

/** 解析分隔行 `|:---|---:|:--:|` → 对齐数组；不是合法分隔行时返回 null。 */
function parseDelimiterRow(row: string): Align[] | null {
  const cells = splitRow(row)
  if (!cells.length) return null
  const out: Align[] = []
  for (const c of cells) {
    const t = c.trim()
    if (!/^:?-+:?$/.test(t)) return null
    const left = t.startsWith(':')
    const right = t.endsWith(':')
    out.push(left && right ? 'center' : right ? 'right' : left ? 'left' : null)
  }
  return out
}

/** 当前行与其下一行是否构成 GFM 表格块。要求表头含竖线且列数一致（防把普通段落误判成表）。 */
function isTableStart(lines: string[], i: number): boolean {
  const header = lines[i]
  if (!header || !header.includes('|')) return false
  const delim = lines[i + 1]
  if (!delim) return false
  const align = parseDelimiterRow(delim)
  if (!align) return false
  return splitRow(header).length === align.length
}

export function MarkdownLite({ text }: { text: string }) {
  return <div className="md">{renderBlocks(text.split('\n'))}</div>
}

/**
 * 逐行扫描，产出块级节点数组。
 * 独立成函数是为了让**嵌套列表**能把子块递归渲染后塞进同一个 <li>，
 * 而不是把子列表压平成兄弟项（历史 bug），也不用套一层多余的 .md 容器。
 */
function renderBlocks(lines: string[]): React.ReactNode[] {
  const out: React.ReactNode[] = []
  let i = 0
  let key = 0

  while (i < lines.length) {
    const line = lines[i]

    // 1. 代码围栏
    if (line.startsWith('```')) {
      const lang = line.slice(3).trim()
      const buf: string[] = []
      i++
      while (i < lines.length && !lines[i].startsWith('```')) {
        buf.push(lines[i])
        i++
      }
      i++
      out.push(<CodeBlock key={key++} code={buf.join('\n')} lang={lang} />)
      continue
    }

    // 2. GFM 表格（必须早于 hr / 列表 / 段落判定）
    if (isTableStart(lines, i)) {
      const header = splitRow(lines[i])
      const align = parseDelimiterRow(lines[i + 1]) ?? []
      i += 2
      const rows: string[][] = []
      while (i < lines.length && lines[i].trim() !== '' && lines[i].includes('|')) {
        rows.push(splitRow(lines[i]))
        i++
      }
      const cellStyle = (n: number): React.CSSProperties | undefined => {
        const a = align[n]
        // left 是表格默认对齐，不冗余输出内联样式
        return a === 'center' || a === 'right' ? { textAlign: a } : undefined
      }
      out.push(
        <div className="md-table-wrap" key={key++}>
          <table>
            <thead>
              <tr>
                {header.map((c, n) => (
                  <th key={n} style={cellStyle(n)}>{inline(c)}</th>
                ))}
              </tr>
            </thead>
            <tbody>
              {rows.map((r, ri) => (
                <tr key={ri}>
                  {header.map((_, n) => (
                    // 缺列补空；超出的列并入最后一列，避免内容丢失（GFM 宽松处理）
                    <td key={n} style={cellStyle(n)}>
                      {inline(n < header.length - 1 ? (r[n] ?? '') : r.slice(header.length - 1).join(' | '))}
                    </td>
                  ))}
                </tr>
              ))}
            </tbody>
          </table>
        </div>,
      )
      continue
    }

    // 3. 分隔线
    if (isHr(line)) {
      out.push(<hr key={key++} />)
      i++
      continue
    }

    // 4. ATX 标题：产出真实语义标签，让 .md h1~h6 的层级样式生效
    const heading = /^(#{1,6})\s+(.*)$/.exec(line)
    if (heading) {
      const level = heading[1].length
      const tags = ['h1', 'h2', 'h3', 'h4', 'h5', 'h6'] as const
      const Tag = tags[level - 1]
      out.push(<Tag key={key++}>{inline(heading[2].trim())}</Tag>)
      i++
      continue
    }

    // 5. setext 标题（`标题` 换行 `===` → h1，`---` → h2）
    if (
      line.trim() !== '' &&
      i + 1 < lines.length &&
      !line.includes('|') &&
      /^ {0,3}=+\s*$/.test(lines[i + 1])
    ) {
      out.push(<h1 key={key++}>{inline(line.trim())}</h1>)
      i += 2
      continue
    }
    if (
      line.trim() !== '' &&
      i + 1 < lines.length &&
      !line.includes('|') &&
      /^ {0,3}-+\s*$/.test(lines[i + 1]) &&
      !isHr(line)
    ) {
      out.push(<h2 key={key++}>{inline(line.trim())}</h2>)
      i += 2
      continue
    }

    // 6. 无序列表（含任务列表，按缩进递归嵌套）
    const ulm = UL_RE.exec(line)
    if (ulm) {
      const res = parseList(lines, i, indentOf(line), false, 0)
      out.push(<React.Fragment key={key++}>{res.node}</React.Fragment>)
      i = res.next
      continue
    }

    // 7. 有序列表（历史完全缺此分支，"1. 2. 3." 的编号清单会被 join 成一大段文字）
    const olm = OL_RE.exec(line)
    if (olm) {
      const res = parseList(lines, i, indentOf(line), true, 0)
      out.push(<React.Fragment key={key++}>{res.node}</React.Fragment>)
      i = res.next
      continue
    }

    // 8. 引用
    if (line.startsWith('> ')) {
      const buf: string[] = []
      while (i < lines.length && lines[i].startsWith('> ')) {
        buf.push(lines[i].slice(2))
        i++
      }
      out.push(<blockquote key={key++}>{inline(buf.join(' '))}</blockquote>)
      continue
    }

    if (line.trim() === '') {
      i++
      continue
    }

    // 9. 普通段落（连续的标题/列表/引用/代码围栏/表格/分隔线都不算段落内）
    const buf: string[] = []
    while (i < lines.length) {
      const l = lines[i]
      if (
        l.trim() === '' ||
        l.startsWith('```') ||
        isHr(l) ||
        // setext 的 === 下划线不归 isHr 管（isHr 只认 - * _），必须在此单独拦截，
        // 否则它会被当成段落正文吃进 buf，收口逻辑永远看不到它
        /^ {0,3}=+\s*$/.test(l) ||
        isTableStart(lines, i) ||
        UL_RE.test(l) ||
        OL_RE.test(l) ||
        /^#{1,6}\s+/.test(l) ||
        l.startsWith('> ')
      ) {
        break
      }
      buf.push(l)
      i++
    }
    // 兜底防死循环：极端情况下（首行即被上面条件命中）至少消费一行
    if (!buf.length) {
      buf.push(line)
      i++
    }

    // setext 标题收口：段落紧随的 `===` / `---` 下划线行必须被消费掉，
    // 否则会作为 "===" 纯文本单独成段（历史 bug：只在段首判一次，多行段落必漏）。
    // 注意此处判定在 isHr 之后、且中间没有空行，语义对齐 GFM 的 setext 规则。
    if (i < lines.length && !isHr(buf[buf.length - 1])) {
      const underline = /^ {0,3}(=+|-+)\s*$/.exec(lines[i])
      if (underline) {
        const isH1 = underline[1].startsWith('=')
        const text = buf.join(' ').trim()
        out.push(isH1 ? <h1 key={key++}>{inline(text)}</h1> : <h2 key={key++}>{inline(text)}</h2>)
        i++
        continue
      }
    }

    // 硬换行：行尾两空格或反斜杠 → <br />（历史 bug：无脑 join(' ') 把多行输出揉成一坨）
    const para: React.ReactNode[] = []
    buf.forEach((l, idx) => {
      const hard = /( {2,}|\\)$/.test(l)
      para.push(inline(hard ? l.replace(/( {2,}|\\)$/, '') : l))
      if (idx < buf.length - 1) {
        para.push(hard ? <br key={`br-${idx}`} /> : ' ')
      }
    })
    out.push(<p key={key++}>{para}</p>)
  }

  return out
}

type ListItem = { text: string; task?: boolean; sub: string[] }

/**
 * 解析一个列表块（从 start 行开始，缩进恰为 indent 的项属于本层）。
 * 缩进更深的后续行归入当前项的子块，递归渲染后塞进 <li>，从而保留层级。
 */
function parseList(
  lines: string[],
  start: number,
  indent: number,
  ordered: boolean,
  depth: number,
): { node: React.ReactNode; next: number } {
  const items: ListItem[] = []
  let startNum = 1
  let i = start

  while (i < lines.length) {
    const l = lines[i]
    if (l.trim() === '') break
    const ind = indentOf(l)
    const m = (ordered ? OL_RE : UL_RE).exec(l)
    if (!m || ind !== indent) {
      // 同层级但换了列表类型（如 ul 里出现 1.）→ 本层结束，交给外层重新分派
      break
    }
    if (!items.length && ordered) {
      startNum = parseInt(m[2] ?? '1', 10) || 1
    }
    let text = (ordered ? m[3] : m[2]) ?? ''
    let task: boolean | undefined
    if (!ordered) {
      const mTask = /^\[([ xX])\]\s+(.*)$/.exec(text)
      if (mTask) {
        task = mTask[1].toLowerCase() === 'x'
        text = mTask[2]
      }
    }

    // 收集本项的子块：缩进比本层更深的连续行（含空行分隔的多段子内容）
    let j = i + 1
    const sub: string[] = []
    while (j < lines.length) {
      if (lines[j].trim() === '') {
        // 空行后若仍是本项的子内容则继续，否则结束
        let k = j + 1
        while (k < lines.length && lines[k].trim() === '') k++
        if (k < lines.length && indentOf(lines[k]) > indent) {
          sub.push('')
          j++
          continue
        }
        break
      }
      if (indentOf(lines[j]) <= indent) break
      sub.push(lines[j])
      j++
    }

    items.push({ text, task, sub })
    i = j
  }

  const renderItem = (it: ListItem, n: number) => {
    // 子块反缩进到本层基准后再递归，任何深度的嵌套都能正确还原
    const subNodes: React.ReactNode[] = it.sub.length
      ? renderBlocks(dedent(it.sub))
      : []
    const label = inline(it.text)
    if (it.task === undefined) {
      return (
        <li key={n}>
          {label}
          {subNodes}
        </li>
      )
    }
    return (
      <li key={n} className="md-task">
        <span className="md-task-label">
          <input type="checkbox" checked={it.task} disabled readOnly />
          <span>{label}</span>
        </span>
        {subNodes}
      </li>
    )
  }

  const node = ordered ? (
    <ol start={startNum !== 1 ? startNum : undefined}>
      {items.map(renderItem)}
    </ol>
  ) : (
    <ul>{items.map(renderItem)}</ul>
  )

  // depth 仅用于调试语义，保留参数以免调用点分叉
  void depth
  return { node, next: i }
}

/** 去掉子块公共缩进，使递归渲染时左边界归零。 */
function dedent(lines: string[]): string[] {
  const widths = lines.filter((l) => l.trim() !== '').map(indentOf)
  const base = widths.length ? Math.min(...widths) : 0
  return lines.map((l) => (l.trim() === '' ? '' : l.slice(base)))
}

/** 行内解析：两级方案 —— 先按原子标记切分，粗体/删除线/斜体内部再递归解析（支持嵌套）。 */
function inline(text: string): React.ReactNode {
  const parts: React.ReactNode[] = []
  const re = new RegExp(INLINE_SOURCE, 'g')
  let last = 0
  let m: RegExpExecArray | null
  let k = 0
  const push = (node: React.ReactNode) => parts.push(<React.Fragment key={k++}>{node}</React.Fragment>)

  while ((m = re.exec(text))) {
    if (m.index > last) parts.push(...linkifyPaths(text.slice(last, m.index)))
    const tok = m[0]

    if (tok.charCodeAt(0) === 96 /* ` */) {
      const inner = tok.slice(1, -1)
      // 行内代码为真实文件路径时，渲染为高亮路径胶囊（对齐桌面端 PathLink）
      if (isPotentialPath(inner)) push(<PathChip path={inner} />)
      else push(<code>{inner}</code>)
    } else if (tok.charCodeAt(0) === 91 /* [ */) {
      const lm = /^\[([^\]]*)\]\(([^)]*)\)$/.exec(tok)
      const url = lm?.[2]?.trim() ?? ''
      // 只放行 http(s)，防 javascript: 注入；其余（相对路径等）保留原始文本
      if (lm && /^https?:\/\//i.test(url)) {
        push(
          <a href={url} target="_blank" rel="noreferrer noopener">
            {lm[1] ? inline(lm[1]) : url}
          </a>,
        )
      } else {
        parts.push(...linkifyPaths(tok))
      }
    } else if (tok.startsWith('**') || tok.startsWith('__')) {
      push(<strong>{inline(tok.slice(2, -2))}</strong>)
    } else if (tok.startsWith('~~')) {
      push(<del>{inline(tok.slice(2, -2))}</del>)
    } else {
      // *斜体* / _斜体_
      const inner = tok.slice(1, -1)
      const before = text[m.index - 1]
      const after = text[m.index + tok.length]
      // GFM 语义：词内下划线（snake_case、workspace_id）不是强调，必须原样保留
      const inWord =
        tok.startsWith('_') &&
        ((!!before && /\w/.test(before)) || (!!after && /\w/.test(after)))
      if (!inner.trim() || inWord || /\s$/.test(inner)) {
        parts.push(...linkifyPaths(tok))
      } else {
        push(<em>{inline(inner)}</em>)
      }
    }
    last = m.index + tok.length
  }
  if (last < text.length) parts.push(...linkifyPaths(text.slice(last)))
  if (!parts.length) return text
  return parts
}
