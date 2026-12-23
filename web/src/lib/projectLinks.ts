/**
 * 关联项目：可视化列表 ↔ 文本直编 的双向转换、校验与差异统计。
 *
 * 对齐老版本 harness_mini（src/utils/projectLinks.ts），但按 Web 端「行内即时落库」的既有风格
 * 做了收敛：本文件只负责**纯逻辑**（序列化 / 解析 / 校验 / 差异），不含任何 IO——
 * 具体落库由 ProjectModal 调用 store 的 add/update/delete 完成。
 *
 * 设计约束（违反任一条都会对用户「静默欺骗」）：
 * 1. 用户可写的数据只有 `path` + `description`；`### 目录名`、对方项目自身约束、优先级声明
 *    全部由后端按路径实时派生，**不在文本中编辑、也不参与解析**。
 * 2. 文本语法为「块」结构：每个块以 `path:` 行开头，其余行全部属于该块说明；
 *    独立的 `---` 行仅作视觉分隔被忽略（说明中若需单独一行 `-`，写成 `----` 即可不被吃掉）。
 *    逐行解析而非按分隔符 split，天然消除「说明里出现 --- 就歧义」的问题。
 * 3. 说明里若真要出现 `path:` / `---` 开头的行，序列化时前置一个空格转义，解析时还原，
 *    保证「可视化 → 文本 → 可视化」往返无损。
 */
import type { ProjectLink } from '../types'

const PATH_LINE = /^path\s*[:：]\s*(.*)$/i
const SEPARATOR_LINE = /^---\s*$/
/** 转义行：说明正文中以 path: / --- 开头时，序列化会前置一个空格；解析时据此还原 */
const ESCAPED_LINE = /^ (?:path\s*[:：]|---\s*$)/i

/** 路径归一：与 ProjectModal 里 normPath 同口径（大小写 + 分隔符 + 末尾斜杠） */
export function normLinkPath(p: string): string {
  return p.trim().replace(/\\/g, '/').toLowerCase().replace(/\/+$/, '')
}

export interface ParseIssue {
  /** 出问题的行号（1 开始，针对规范化换行后的文本） */
  line?: number
  message: string
}

/** 文本解析出的条目：只有 path + description 是用户可写数据 */
export interface ParsedLink {
  path: string
  description: string
}

export interface ParseResult {
  ok: boolean
  links: ParsedLink[]
  issues: ParseIssue[]
}

/** 文本模式空状态的占位模板（保证用户无需记忆语法） */
export const LINKS_TEXT_TEMPLATE = `path: F:\\WorkSpace\\Other\\harness_mini
写清该目录与本项目的关系：用途、依赖方向、目录约定、注意事项（支持 Markdown）。

---

path: D:\\Work\\Another
说明写在这里。
`

/** 可视化列表 → 文本（必然无损：可视化产出的数据一定能被 parseLinks 还原） */
export function serializeLinks(links: { path: string; description: string }[]): string {
  return links
    .map((l) => {
      const path = l.path.trim()
      const desc = (l.description ?? '').trim()
      if (!desc) return `path: ${path}`
      // 说明内若有会被误判为块边界的行，前置一个空格转义，避免往返时静默多出/丢掉条目
      const body = desc
        .split('\n')
        .map((line) => (PATH_LINE.test(line) || SEPARATOR_LINE.test(line) ? ` ${line}` : line))
        .join('\n')
      return `path: ${path}\n${body}`
    })
    .join('\n\n---\n\n')
}

export interface LinkChangeSummary {
  /** 文本中出现、已保存数据里没有的条目数 */
  added: number
  /** 路径命中但说明变化的条目数 */
  updated: number
  /** 已保存但文本里被删掉的条目数 */
  removed: number
  /** 文本识别到的总条目数 */
  total: number
  /** 有任何增/改/删即为 true（驱动「应用文本」按钮可点与徽标） */
  changed: boolean
}

/**
 * 文本变化监控：把「文本解析出的新列表」与「已保存列表」做集合对比，供 UI 实时展示改动。
 * 按 path（normLinkPath 归一）配对而非 id —— 文本里的 id 是解析时重新匹配出来的，不能作为差异依据。
 */
export function linkChangeSummary(
  next: { path: string; description: string }[],
  base: { path: string; description: string }[],
): LinkChangeSummary {
  let added = 0
  let updated = 0
  for (const n of next) {
    const b = base.find((o) => normLinkPath(o.path) === normLinkPath(n.path))
    if (!b) added++
    else if ((b.description ?? '').trim() !== (n.description ?? '').trim()) updated++
  }
  const removed = base.filter((b) => !next.some((n) => normLinkPath(n.path) === normLinkPath(b.path))).length
  return { added, updated, removed, total: next.length, changed: added + updated + removed > 0 }
}

/**
 * 文本 → 条目，并补齐可视化模式已有的三道校验：
 * path 非空 / 不能是项目自身目录 / 同目录不可重复（大小写与分隔符归一后比较）。
 *
 * 任一校验失败即 ok=false：调用方据此**拦截落库与切回可视化**，
 * 否则会把用户手写错的内容当成正确数据静默吞掉。
 */
export function parseLinks(text: string, opts: { selfPath?: string | null } = {}): ParseResult {
  const issues: ParseIssue[] = []
  const blocks: { line: number; path: string; body: string[] }[] = []
  let cur: { line: number; path: string; body: string[] } | null = null

  const lines = (text ?? '').replace(/\r\n?/g, '\n').split('\n')
  lines.forEach((raw, idx) => {
    const lineNo = idx + 1
    if (SEPARATOR_LINE.test(raw)) return // 视觉分隔，忽略
    const m = PATH_LINE.exec(raw)
    if (m) {
      if (cur) blocks.push(cur)
      cur = { line: lineNo, path: m[1].trim(), body: [] }
      return
    }
    // 转义行：去掉一个前导空格还原为正文（说明里合法出现 path: / --- 的情形）
    if (ESCAPED_LINE.test(raw)) {
      if (cur) cur.body.push(raw.slice(1))
      else issues.push({ line: lineNo, message: `第 ${lineNo} 行不属于任何「path:」块` })
      return
    }
    if (!cur) {
      if (raw.trim()) issues.push({ line: lineNo, message: `第 ${lineNo} 行不属于任何「path:」块（每块须以「path: 目录」开头）` })
      return
    }
    cur.body.push(raw)
  })
  if (cur) blocks.push(cur)

  const links: ParsedLink[] = []
  blocks.forEach((b) => {
    const label = b.path ? `「${baseName(b.path)}」` : `第 ${b.line} 行的块`
    if (!b.path) {
      issues.push({ line: b.line, message: `${label}缺少路径（格式：path: 目录绝对路径）` })
      return
    }
    if (opts.selfPath && normLinkPath(b.path) === normLinkPath(opts.selfPath)) {
      issues.push({ line: b.line, message: `${label}是本项目自身目录，不能关联自己` })
      return
    }
    if (links.some((l) => normLinkPath(l.path) === normLinkPath(b.path))) {
      issues.push({ line: b.line, message: `${label}路径与上方条目重复` })
      return
    }
    links.push({ path: b.path, description: b.body.join('\n').trim() })
  })

  return { ok: issues.length === 0, links, issues }
}

/** 目录名（用于提示文案），与 ProjectModal 内展示口径一致 */
function baseName(p: string): string {
  return p.split(/[\\/]/).filter(Boolean).pop() || p
}

/**
 * 文本草稿 → 增量落库计划（只算出「该新増什么 / 改什么 / 删什么」，不执行）。
 * 按 path 归一对齐已保存列表：命中即改（复用原 id，走 update），未命中即增，
 * 已保存但文本里没有的即删。这样文本模式也能保持 Web 端「行内即时落库」的语义。
 */
export function planLinkSync(
  next: ParsedLink[],
  saved: ProjectLink[],
): { toAdd: ParsedLink[]; toUpdate: { id: string; path: string; description: string }[]; toDelete: string[] } {
  const toAdd: ParsedLink[] = []
  const toUpdate: { id: string; path: string; description: string }[] = []
  for (const n of next) {
    const hit = saved.find((o) => normLinkPath(o.path) === normLinkPath(n.path))
    if (!hit) toAdd.push(n)
    else if (hit.path !== n.path || (hit.description ?? '') !== n.description)
      toUpdate.push({ id: hit.id, path: n.path, description: n.description })
  }
  const toDelete = saved
    .filter((o) => !next.some((n) => normLinkPath(n.path) === normLinkPath(o.path)))
    .map((o) => o.id)
  return { toAdd, toUpdate, toDelete }
}
