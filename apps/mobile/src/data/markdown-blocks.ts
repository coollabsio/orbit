/**
 * Markdown (the assistant's answers) as blocks and inline marks, for a native renderer: headings, paragraphs, lists
 * (nested, numbered, tasks), quotes, fenced code, tables and rules; strong, emphasis, strike, code and links. Like the
 * web's renderer it is a small line parser, not CommonMark: it reads what models write. No React.
 */

import { pushRoute } from './push-route'

export type Inline =
  | { type: 'text'; text: string }
  | { type: 'strong' | 'em' | 'strike'; children: Inline[] }
  | { type: 'code'; text: string }
  | { type: 'link'; href: string; children: Inline[] }

export type ListItem = { checked: boolean | null; inline: Inline[]; children: Block[] }

export type Block =
  | { type: 'paragraph'; inline: Inline[] }
  | { type: 'heading'; level: number; inline: Inline[] }
  | { type: 'list'; ordered: boolean; start: number; items: ListItem[] }
  | { type: 'quote'; blocks: Block[] }
  | { type: 'code'; lang: string; text: string }
  | { type: 'table'; header: Inline[][]; rows: Inline[][][] }
  | { type: 'rule' }

/* ---------- inline ---------- */

// the first mark of a text: code, a link, strong, strike, emphasis or a bare URL
const MARK =
  /`([^`\n]+)`|\[([^\]\n]+)\]\(([^)\s]+)(?:\s+"[^"]*")?\)|\*\*(?=\S)([\s\S]*?\S)\*\*(?!\*)|__(?=\S)([\s\S]*?\S)__(?!_)|~~(?=\S)([\s\S]*?\S)~~|\*(?=[^\s*])([^*\n]*?[^\s*])\*|_(?=[^\s_])([^_\n]*?[^\s_])_|(https?:\/\/[^\s<>()]*[^\s<>().,;:!?'"])/

// letters and digits, without Unicode property escapes (Hermes)
const wordChar = (c: string | undefined) => !!c && /[A-Za-z0-9\u00C0-\uFFFF]/.test(c)

export function parseInline(text: string): Inline[] {
  const out: Inline[] = []
  const push = (node: Inline) => {
    const last = out[out.length - 1]
    if (node.type === 'text' && last?.type === 'text') last.text += node.text
    else out.push(node)
  }
  let rest = text
  while (rest) {
    const m = MARK.exec(rest)
    if (!m) {
      push({ type: 'text', text: rest })
      break
    }
    const before = rest.slice(0, m.index)
    const after = rest.slice(m.index + m[0].length)
    // _emphasis_ only between words: snake_case stays as written
    if (m[8] !== undefined && (wordChar(before.slice(-1)) || wordChar(after[0]))) {
      push({ type: 'text', text: before + m[0].slice(0, 1) })
      rest = m[0].slice(1) + after
      continue
    }
    if (before) push({ type: 'text', text: before })
    if (m[1] !== undefined) push({ type: 'code', text: m[1] })
    else if (m[2] !== undefined) push({ type: 'link', href: m[3]!, children: parseInline(m[2]) })
    else if (m[4] !== undefined || m[5] !== undefined) push({ type: 'strong', children: parseInline((m[4] ?? m[5])!) })
    else if (m[6] !== undefined) push({ type: 'strike', children: parseInline(m[6]) })
    else if (m[7] !== undefined || m[8] !== undefined) push({ type: 'em', children: parseInline((m[7] ?? m[8])!) })
    else push({ type: 'link', href: m[9]!, children: [{ type: 'text', text: m[9]! }] })
    rest = after
  }
  return out
}

/* ---------- blocks ---------- */

const FENCE = /^\s*(```|~~~)\s*([\w+-]*)/
const RULE = /^\s*([-*_])(\s*\1){2,}\s*$/
const HEADING = /^\s{0,3}(#{1,6})\s+(.*?)\s*#*\s*$/
const QUOTE = /^\s*>\s?(.*)$/
const ITEM = /^(\s*)([-*+]|(\d{1,9})[.)])\s+(.*)$/
const TABLE_SEPARATOR = /^\s*\|?\s*:?-+:?\s*(\|\s*:?-+:?\s*)*\|?\s*$/

const indentOf = (line: string) => line.length - line.trimStart().length

function cells(line: string): string[] {
  let row = line.trim()
  if (row.startsWith('|')) row = row.slice(1)
  if (row.endsWith('|')) row = row.slice(0, -1)
  return row.split('|').map((cell) => cell.trim())
}

function startsBlock(lines: string[], i: number): boolean {
  const line = lines[i]!
  return FENCE.test(line) || RULE.test(line) || HEADING.test(line) || QUOTE.test(line) || ITEM.test(line) || isTable(lines, i)
}

function isTable(lines: string[], i: number): boolean {
  return lines[i]!.includes('|') && i + 1 < lines.length && lines[i + 1]!.includes('-') && TABLE_SEPARATOR.test(lines[i + 1]!)
}

/** One list at lines[start] (an item at indent): its items, with deeper items and indented lines as their content. */
function parseList(lines: string[], start: number): { block: Block; next: number } {
  const first = ITEM.exec(lines[start]!)!
  const indent = first[1]!.length
  const ordered = first[3] !== undefined
  const items: ListItem[] = []
  let i = start
  while (i < lines.length) {
    const m = ITEM.exec(lines[i]!)
    if (!m || m[1]!.length !== indent || (m[3] !== undefined) !== ordered) break
    let text = m[4]!
    let checked: boolean | null = null
    const task = /^\[([ xX])\]\s+(.*)$/.exec(text)
    if (task) {
      checked = task[1] !== ' '
      text = task[2]!
    }
    i++
    const inner: string[] = []
    // the item's own lines: deeper ones, and blank lines followed by a deeper one
    while (i < lines.length) {
      const line = lines[i]!
      if (!line.trim()) {
        let j = i
        while (j < lines.length && !lines[j]!.trim()) j++
        if (j < lines.length && indentOf(lines[j]!) > indent) {
          i = j
          continue
        }
        break
      }
      if (indentOf(line) <= indent) break
      inner.push(line)
      i++
    }
    // lines before the first nested block continue the item's text
    let k = 0
    while (k < inner.length && !startsBlock(inner, k)) text += ` ${inner[k++]!.trim()}`
    items.push({ checked, inline: parseInline(text), children: parseLines(inner.slice(k)) })
    // a blank line between two items of the list keeps it one list
    let j = i
    while (j < lines.length && !lines[j]!.trim()) j++
    const again = j < lines.length ? ITEM.exec(lines[j]!) : null
    if (again && again[1]!.length === indent && (again[3] !== undefined) === ordered) i = j
  }
  return { block: { type: 'list', ordered, start: ordered ? Number(first[3]) : 1, items }, next: i }
}

function parseLines(lines: string[]): Block[] {
  const blocks: Block[] = []
  let i = 0
  while (i < lines.length) {
    const line = lines[i]!
    if (!line.trim()) {
      i++
      continue
    }
    const fence = FENCE.exec(line)
    if (fence) {
      const body: string[] = []
      i++
      while (i < lines.length && !lines[i]!.trim().startsWith(fence[1]!)) body.push(lines[i++]!)
      i++ // the closing fence, when the stream has sent it
      blocks.push({ type: 'code', lang: fence[2] ?? '', text: body.join('\n') })
      continue
    }
    if (RULE.test(line)) {
      blocks.push({ type: 'rule' })
      i++
      continue
    }
    const heading = HEADING.exec(line)
    if (heading) {
      blocks.push({ type: 'heading', level: heading[1]!.length, inline: parseInline(heading[2]!) })
      i++
      continue
    }
    if (QUOTE.test(line)) {
      const quoted: string[] = []
      while (i < lines.length && QUOTE.test(lines[i]!)) quoted.push(QUOTE.exec(lines[i++]!)![1]!)
      blocks.push({ type: 'quote', blocks: parseLines(quoted) })
      continue
    }
    if (ITEM.test(line)) {
      const { block, next } = parseList(lines, i)
      blocks.push(block)
      i = next
      continue
    }
    if (isTable(lines, i)) {
      const header = cells(line)
      const rows: Inline[][][] = []
      i += 2
      while (i < lines.length && lines[i]!.includes('|') && lines[i]!.trim()) {
        const row = cells(lines[i++]!)
        rows.push(header.map((_, c) => (row[c] ? parseInline(row[c]!) : [])))
      }
      blocks.push({ type: 'table', header: header.map((cell) => parseInline(cell)), rows })
      continue
    }
    const paragraph = [line.trim()]
    i++
    while (i < lines.length && lines[i]!.trim() && !startsBlock(lines, i)) paragraph.push(lines[i++]!.trim())
    blocks.push({ type: 'paragraph', inline: parseInline(paragraph.join('\n')) })
  }
  return blocks
}

export function parseMarkdown(markdown: string): Block[] {
  return parseLines(markdown.replace(/\r\n?/g, '\n').split('\n'))
}

/* ---------- links ---------- */

/**
 * Where a link of an answer goes: a path of Orbit (relative, or on the session's server) to the app's screen for it,
 * or to the server when the app has none; a web link to the browser. `null` for any other scheme.
 */
export function linkRoute(href: string, server: string): { route: string } | { url: string } | null {
  const origin = server.replace(/\/+$/, '')
  let path: string | null = null
  if (href.startsWith('/') && !href.startsWith('//')) path = href
  else if (href === origin || href.startsWith(`${origin}/`)) path = href.slice(origin.length) || '/'
  if (path !== null) {
    const route = pushRoute(path)
    return route ? { route } : { url: origin + path }
  }
  return /^https?:\/\//i.test(href) ? { url: href } : null
}
