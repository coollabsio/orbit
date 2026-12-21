// Markdown rendering pipeline ported from the chat reference MessageItem.tsx (lines ~1009-1560):
// block parser (fenced code, headings, quotes, lists) -> inline markdown ->
// mentionify -> linkify. Custom regex parser, zero dependencies. Shared by
// message content and embed cards.
import { Fragment } from 'react'
import { MagicStar } from 'reicon-react'
import { proxiedImageUrl } from '@orbit/editor/outsideUrl'
import { appNavigate, internalPath } from './navigateBridge'
import { CodeBlock } from '@/components/common/CodeBlock'
import { EmojiShortcode } from '@/components/common/Emoji'
import { InternalLink } from '@/components/common/InternalLink'
import { MarkdownText } from '@/components/common/MarkdownText'
import { ProfileTrigger } from '@/components/common/ProfileTrigger'
import { Spoiler } from '@/components/common/Spoiler'
import { Checkbox } from '@/components/ui/checkbox'
import { cn } from './utils'
import { InternalLinkContext } from './internalLinkContext'
import { MarkdownTextContext } from './markdownTextContext'
import { isMentionBoundary, mentionedUserId, type MentionToken } from './mentions'

/* ---------- inline (the chat reference linkify / mentionify / renderMarkdownText) ---------- */

function safeHref(url: string): string {
  return /^https?:\/\//i.test(url) ? url : '#'
}

/** GitHub octicons for issue / pull / discussion / repo links (16×16, currentColor). */
function githubGlyph(kind: 'issue' | 'pull' | 'discussion' | 'repo'): React.ReactNode {
  const paths: Record<string, string> = {
    issue:
      'M8 9.5a1.5 1.5 0 1 0 0-3 1.5 1.5 0 0 0 0 3Z M8 0a8 8 0 1 1 0 16A8 8 0 0 1 8 0ZM1.5 8a6.5 6.5 0 1 0 13 0 6.5 6.5 0 0 0-13 0Z',
    pull: 'M1.5 3.25a2.25 2.25 0 1 1 3 2.122v5.256a2.251 2.251 0 1 1-1.5 0V5.372A2.25 2.25 0 0 1 1.5 3.25Zm5.677-.177L9.573.677A.25.25 0 0 1 10 .854V2.5h1A2.5 2.5 0 0 1 13.5 5v5.628a2.251 2.251 0 1 1-1.5 0V5a1 1 0 0 0-1-1h-1v1.646a.25.25 0 0 1-.427.177L7.177 3.427a.25.25 0 0 1 0-.354ZM3.75 2.5a.75.75 0 1 0 0 1.5.75.75 0 0 0 0-1.5Zm0 9.5a.75.75 0 1 0 0 1.5.75.75 0 0 0 0-1.5Zm8.25.75a.75.75 0 1 0 1.5 0 .75.75 0 0 0-1.5 0Z',
    discussion:
      'M1.75 1h8.5c.966 0 1.75.784 1.75 1.75v5.5A1.75 1.75 0 0 1 10.25 10H7.061l-2.574 2.573A1.458 1.458 0 0 1 2 11.543V10h-.25A1.75 1.75 0 0 1 0 8.25v-5.5C0 1.784.784 1 1.75 1ZM1.5 2.75v5.5c0 .138.112.25.25.25h1a.75.75 0 0 1 .75.75v2.19l2.72-2.72a.749.749 0 0 1 .53-.22h3.5a.25.25 0 0 0 .25-.25v-5.5a.25.25 0 0 0-.25-.25h-8.5a.25.25 0 0 0-.25.25Zm13 2a.25.25 0 0 0-.25-.25h-.5a.75.75 0 0 1 0-1.5h.5c.966 0 1.75.784 1.75 1.75v5.5A1.75 1.75 0 0 1 14.25 12H14v1.543a1.458 1.458 0 0 1-2.487 1.03L9.22 12.28a.749.749 0 0 1 .326-1.275.749.749 0 0 1 .734.215l2.22 2.22v-2.19a.75.75 0 0 1 .75-.75h1a.25.25 0 0 0 .25-.25Z',
    repo: 'M8 0c4.42 0 8 3.58 8 8a8.013 8.013 0 0 1-5.45 7.59c-.4.08-.55-.17-.55-.38 0-.27.01-1.13.01-2.2 0-.75-.25-1.23-.54-1.48 1.78-.2 3.65-.88 3.65-3.95 0-.88-.31-1.59-.82-2.15.08-.2.36-1.02-.08-2.12 0 0-.67-.22-2.2.82-.64-.18-1.32-.27-2-.27-.68 0-1.36.09-2 .27-1.53-1.03-2.2-.82-2.2-.82-.44 1.1-.16 1.92-.08 2.12-.51.56-.82 1.28-.82 2.15 0 3.06 1.86 3.75 3.64 3.95-.23.2-.44.55-.51 1.07-.46.21-1.61.55-2.33-.66-.15-.24-.6-.83-1.23-.82-.67.01-.27.38.01.53.34.19.73.9.82 1.13.16.45.68 1.31 2.69.94 0 .67.01 1.3.01 1.49 0 .21-.15.45-.55.38A7.995 7.995 0 0 1 0 8c0-4.42 3.58-8 8-8Z',
  }
  return (
    <svg className={cn('mr-1 inline align-[-2px]', kind === 'issue' || kind === 'pull' ? 'text-[#3fb950]' : 'text-muted-foreground')} width="14" height="14" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true">
      <path d={paths[kind]} />
    </svg>
  )
}

/** Bare github.com URLs render like GitHub does: state icon + "owner/repo#123" (or "owner/repo"). */
function githubLink(url: string): { kind: 'issue' | 'pull' | 'discussion' | 'repo'; label: string } | null {
  const match = url.match(/^https?:\/\/github\.com\/([\w.-]+)\/([\w.-]+?)(?:\/(issues|pull|discussions)\/(\d+))?(?:[/?#].*)?$/)
  if (!match) return null
  const [, owner, repo, section, number] = match
  if (section && number) {
    const kind = section === 'pull' ? 'pull' : section === 'discussions' ? 'discussion' : 'issue'
    return { kind, label: `${owner}/${repo}#${number}` }
  }
  return { kind: 'repo', label: `${owner}/${repo}` }
}


/** Plain text with its emoji as Twemoji images, unless the host draws it (`MarkdownTextContext`). */
function emojify(text: string, key: string): React.ReactNode {
  return <MarkdownText key={key} text={text} />
}

/** `keyPrefix` keeps the keys apart when a caller puts the parts of more than one run of text in one list. */
function linkifyText(text: string, keyPrefix: string): React.ReactNode[] {
  const urlRegex = /https?:\/\/[^\s<>]+/g
  const parts: React.ReactNode[] = []
  let lastIndex = 0
  let match: RegExpExecArray | null
  while ((match = urlRegex.exec(text)) !== null) {
    if (match.index > lastIndex) parts.push(emojify(text.slice(lastIndex, match.index), `${keyPrefix}-text-${lastIndex}`))
    const url = match[0].replace(/[.,!?;:)}\]]+$/, '')
    if (!url) {
      parts.push(match[0])
      lastIndex = match.index + match[0].length
      continue
    }
    const path = internalPath(url)
    const github = path ? null : githubLink(url)
    parts.push(
      github ? (
        <a
          key={`${keyPrefix}-link-${match.index}`}
          href={safeHref(url)}
          target="_blank"
          rel="noopener noreferrer"
          className="font-semibold text-primary hover:underline"
          title={url}
        >
          {githubGlyph(github.kind)}
          {github.label}
        </a>
      ) : path ? (
        <InternalLink key={`${keyPrefix}-link-${match.index}`} url={url} path={path} />
      ) : (
        <a
          key={`${keyPrefix}-link-${match.index}`}
          href={safeHref(url)}
          target="_blank"
          rel="noopener noreferrer"
          className="text-primary hover:underline"
        >
          {url}
        </a>
      ),
    )
    if (url.length < match[0].length) parts.push(match[0].slice(url.length))
    lastIndex = match.index + match[0].length
  }
  if (lastIndex < text.length) parts.push(emojify(text.slice(lastIndex), `${keyPrefix}-text-${lastIndex}`))
  return parts.length > 0 ? parts : [emojify(text, `${keyPrefix}-text-0`)]
}

export function mentionifyText(text: string, keyPrefix: string, mentionTokens: MentionToken[]): React.ReactNode[] {
  if (mentionTokens.length === 0) return linkifyText(text, keyPrefix)

  const sortedTokens = [...mentionTokens]
    .filter(
      (token, index, arr) =>
        token.label && arr.findIndex((other) => other.label.toLowerCase() === token.label.toLowerCase()) === index,
    )
    .sort((left, right) => right.label.length - left.label.length)
  const parts: React.ReactNode[] = []
  let cursor = 0
  let partIndex = 0

  while (cursor < text.length) {
    // an "@" inside a word is an address (dev@orbit.test), not a mention
    const afterWord = cursor > 0 && /[\p{L}\p{N}_.+-]/u.test(text[cursor - 1])
    const matched = afterWord ? undefined : sortedTokens.find((token) => {
      const mentionText = `${token.kind === 'channel' ? '#' : '@'}${token.label.toLowerCase()}`
      if (!text.slice(cursor).toLowerCase().startsWith(mentionText)) return false
      return isMentionBoundary(text[cursor + mentionText.length])
    })
    if (!matched) {
      const nextAt = text.indexOf('@', cursor + 1)
      const nextHash = text.indexOf('#', cursor + 1)
      const candidates = [nextAt, nextHash].filter((index) => index !== -1)
      const end = candidates.length > 0 ? Math.min(...candidates) : text.length
      parts.push(...linkifyText(text.slice(cursor, end), `${keyPrefix}-${cursor}`))
      cursor = end
      continue
    }

    const value = text.slice(cursor, cursor + matched.label.length + 1)
    const key = `${keyPrefix}-mention-${cursor}-${partIndex}`
    parts.push(
      matched.kind === 'assistant' ? (
        // Orbit's mark stands where the "@" was; the "@" stays in the text for copy and for screen readers
        <span
          key={key}
          data-mention="orbit"
          title="Orbit, the assistant. It answers in the thread."
          className="inline-flex items-baseline gap-0.5 rounded-sm bg-primary/12 px-1 font-medium text-primary dark:bg-primary/20"
        >
          <MagicStar aria-hidden="true" className="size-[0.9em] self-center" />
          <span className="sr-only">@</span>
          {value.slice(1)}
        </span>
      ) : matched.kind === 'channel' && matched.href ? (
        <a
          key={key}
          href={matched.href}
          className="cursor-pointer rounded-sm bg-primary/10 px-0.5 font-medium text-primary no-underline hover:underline dark:bg-primary/20"
          onClick={(e) => {
            e.preventDefault()
            e.stopPropagation()
            appNavigate(matched.href!)
          }}
        >
          {value}
        </a>
      ) : (
        // a span, not a button: the name stays part of the text that can be selected and copied
        <ProfileTrigger
          key={key}
          userId={mentionedUserId(matched.label, sortedTokens)}
          name={matched.label}
          inText
          render={<span className="rounded-sm bg-primary/10 px-0.5 font-medium text-primary dark:bg-primary/20" />}
        >
          {value}
        </ProfileTrigger>
      ),
    )
    cursor += matched.label.length + 1
    partIndex += 1
  }

  return parts.length > 0 ? parts : [text]
}

/** The few names that become a character when a message is shown. They come before a custom emoji of the same name. */
export const EMOJI_SHORTCODES: Record<string, string> = {
  white_check_mark: '✅',
  check: '✅',
  heavy_check_mark: '✔️',
  x: '❌',
  cross_mark: '❌',
  crossmark: '❌',
  warning: '⚠️',
  information_source: 'ℹ️',
}

/**
 * `chat`: the rules of Discord, where `__text__` is underline and `||text||` is a spoiler. Without it `__text__` is
 * bold, as in standard markdown, and `||` is text (`a || b` in a task is code, not a secret).
 */
export type MarkdownOptions = { chat?: boolean }

/**
 * Inline markdown. A backslash before an ASCII punctuation character is an escape, as in standard markdown: the
 * character shows without the backslash and starts nothing (`\*not bold\*`, `\:warning:`). Before a letter, a digit
 * or a space the backslash stays (`C:\Users`), and inline code keeps every backslash. A URL in angle brackets
 * (`<https://…>`) is the link alone, as in Discord: the brackets do not show and the host draws no chip or card for it.
 * A bare URL keeps its `_`, `*` and `:` as written.
 * `||text||` is a spoiler in chat and `***text***` is bold italic. A style can hold another one (`**bold with *italic* inside**`).
 */
export function renderMarkdownText(text: string, keyPrefix: string, mentionTokens: MentionToken[] = [], options: MarkdownOptions = {}): React.ReactNode[] {
  const tokenRegex =
    /(\\[!-/:-@[-`{-~]|<https?:\/\/[^\s<>]+>|<img\b[^>]*>|!\[[^\]\n]*\]\(https?:\/\/[^\s)]+\)|\[[^\]\n]+\]\(https?:\/\/[^\s)]+\)|https?:\/\/[^\s<>]*[^\s<>*_~]|:[a-z0-9_+-]+:|`[^`]+`|\|\|.+?\|\||\*\*\*[^*]+?\*\*\*|\*\*(?!\*)(?:[^*]|\*(?!\*))+?\*\*|__(?!_)(?:[^_]|_(?!_))+?__|~~[^~]+?~~|\*[^*\s](?:[^*]|\*\*[^*]+?\*\*)*?\*(?!\*)|\*[^*\s][^*]*?\*|(?<!\w)_[^_\s](?:[^_]|_(?=\w))*?_(?!\w))/g
  const parts: React.ReactNode[] = []
  let lastIndex = 0
  let tokenIndex = 0
  let match: RegExpExecArray | null

  while ((match = tokenRegex.exec(text)) !== null) {
    if (match.index > lastIndex) {
      parts.push(...mentionifyText(text.slice(lastIndex, match.index), `${keyPrefix}-${lastIndex}`, mentionTokens))
    }

    const token = match[0]
    const key = `${keyPrefix}-${match.index}-${tokenIndex}`
    if (token.startsWith('\\')) {
      parts.push(token.slice(1))
    } else if (token.startsWith('<http')) {
      const url = token.slice(1, -1)
      const path = internalPath(url)
      parts.push(
        path ? (
          // the plain link of `InternalLink`: no host, so no chip
          <InternalLinkContext key={key} value={null}>
            <InternalLink url={url} path={path} />
          </InternalLinkContext>
        ) : (
          <a key={key} href={safeHref(url)} target="_blank" rel="noopener noreferrer" className="text-primary hover:underline">
            {url}
          </a>
        ),
      )
    } else if (token.startsWith('http')) {
      // A bare URL is one token, so its `_` and `*` start no style (`PNG_transparency_demo.png`).
      parts.push(...linkifyText(token, key))
    } else if (token.startsWith('<img') || token.startsWith('![')) {
      const htmlSource = token.match(/\ssrc\s*=\s*(["'])(.*?)\1/i)?.[2]
      const htmlAlt = token.match(/\salt\s*=\s*(["'])(.*?)\1/i)?.[2]
      const markdownImage = token.match(/^!\[([^\]\n]*)\]\((https?:\/\/[^\s)]+)\)$/)
      const src = markdownImage?.[2] || htmlSource
      const alt = markdownImage?.[1] ?? htmlAlt ?? 'Image'
      // An image of another server loads through Orbit, so that server does not learn who read the text (a tracking pixel).
      parts.push(src && /^https?:\/\//i.test(src)
        ? <img key={key} src={proxiedImageUrl(src, window.location.origin)} alt={alt} loading="lazy" className="my-2 block h-auto max-w-full rounded-md" />
        : token)
    } else if (token.startsWith('[')) {
      const linkMatch = token.match(/^\[([^\]\n]+)\]\((https?:\/\/[^\s)]+)\)$/)
      if (linkMatch) {
        // the label is already a link: the host puts no link of its own inside it
        const label = <MarkdownTextContext value={null}>{renderMarkdownText(linkMatch[1], `${key}-link`, mentionTokens, options)}</MarkdownTextContext>
        const path = internalPath(linkMatch[2])
        parts.push(
          path ? (
            <InternalLink key={key} url={linkMatch[2]} path={path}>{label}</InternalLink>
          ) : (
            <a key={key} href={safeHref(linkMatch[2])} target="_blank" rel="noopener noreferrer" className="text-primary hover:underline">
              {label}
            </a>
          ),
        )
      } else {
        parts.push(token)
      }
    } else if (token.startsWith('`')) {
      parts.push(
        <code key={key} className="rounded-md bg-muted px-1.5 py-0.5 font-mono text-xs">
          {token.slice(1, -1)}
        </code>,
      )
    } else if (token.startsWith(':')) {
      parts.push(EMOJI_SHORTCODES[token.slice(1, -1)] || <EmojiShortcode key={key} value={token} />)
    } else if (token.startsWith('||')) {
      const inner = renderMarkdownText(token.slice(2, -2), `${key}-spoiler`, mentionTokens, options)
      parts.push(options.chat ? <Spoiler key={key}>{inner}</Spoiler> : <Fragment key={key}>||{inner}||</Fragment>)
    } else if (token.startsWith('***')) {
      parts.push(<strong key={key}><em>{renderMarkdownText(token.slice(3, -3), `${key}-strong-em`, mentionTokens, options)}</em></strong>)
    } else if (token.startsWith('__') && options.chat) {
      parts.push(<u key={key}>{renderMarkdownText(token.slice(2, -2), `${key}-u`, mentionTokens, options)}</u>)
    } else if (token.startsWith('**') || token.startsWith('__')) {
      parts.push(<strong key={key}>{renderMarkdownText(token.slice(2, -2), `${key}-strong`, mentionTokens, options)}</strong>)
    } else if (token.startsWith('~~')) {
      parts.push(<del key={key}>{renderMarkdownText(token.slice(2, -2), `${key}-del`, mentionTokens, options)}</del>)
    } else {
      parts.push(<em key={key}>{renderMarkdownText(token.slice(1, -1), `${key}-em`, mentionTokens, options)}</em>)
    }

    lastIndex = match.index + token.length
    tokenIndex += 1
  }

  if (lastIndex < text.length) {
    parts.push(...mentionifyText(text.slice(lastIndex), `${keyPrefix}-${lastIndex}`, mentionTokens))
  }

  return parts.length > 0 ? parts : [text]
}

/* ---------- blocks (the chat reference renderMarkdownBlocks) ---------- */

function listItem(line: string): { indent: number; ordered: boolean; number: number | null; content: string } | null {
  const match = line.match(/^([ \t]*)([-*+]|\d+[.)])\s+(.+)$/)
  if (!match) return null
  return { indent: match[1].replace(/\t/g, '    ').length, ordered: /^\d/.test(match[2]), number: /^\d/.test(match[2]) ? parseInt(match[2], 10) : null, content: match[3] }
}

function skipListBlank(lines: string[], index: number, minIndent: number): number {
  let next = index
  while (next < lines.length && lines[next].trim() === '') next += 1
  return next > index && (listItem(lines[next] || '')?.indent ?? -1) >= minIndent ? next : index
}

function renderList(lines: string[], start: number, keyPrefix: string, mentionTokens: MentionToken[], options: MarkdownOptions): { node: React.ReactNode; next: number } {
  const first = listItem(lines[start])!
  const items: React.ReactNode[] = []
  let i = start

  while (i < lines.length) {
    i = skipListBlank(lines, i, first.indent)
    const item = listItem(lines[i])
    if (!item || item.indent !== first.indent || item.ordered !== first.ordered) break
    const itemIndex = i++
    const nested: React.ReactNode[] = []
    while (i < lines.length) {
      i = skipListBlank(lines, i, first.indent + 1)
      if ((listItem(lines[i])?.indent ?? -1) <= first.indent) break
      const child = renderList(lines, i, keyPrefix, mentionTokens, options)
      nested.push(child.node)
      i = child.next
    }
    const checklist = !item.ordered ? item.content.match(/^\[([ xX])\](?:\s+|$)(.*)$/) : null
    items.push(
      <li key={`${keyPrefix}-item-${itemIndex}`} className={checklist ? 'list-none' : undefined}>
        {checklist ? (
          <span className="flex items-start gap-2">
            <Checkbox checked={checklist[1].toLowerCase() === 'x'} disabled aria-label={checklist[2]} className="pointer-events-none mt-0.5" />
            <span>{renderMarkdownText(checklist[2], `${keyPrefix}-item-${itemIndex}`, mentionTokens, options)}</span>
          </span>
        ) : renderMarkdownText(item.content, `${keyPrefix}-item-${itemIndex}`, mentionTokens, options)}
        {nested}
      </li>,
    )
  }

  const node = first.ordered
    ? <ol key={`${keyPrefix}-ol-${start}`} className="ml-4 list-decimal" start={first.number ?? 1} data-ordered="true">{items}</ol>
    : <ul key={`${keyPrefix}-ul-${start}`} className="ml-4 list-disc" data-ordered="false">{items}</ul>
  return { node, next: i }
}

function tableCells(line: string): string[] | null {
  if (!line.includes('|')) return null
  return line.trim().replace(/^\|/, '').replace(/\|$/, '').split(/(?<!\\)\|/).map((cell) => cell.trim().replace(/\\\|/g, '|'))
}

export function renderMarkdownBlocks(text: string, keyPrefix: string, mentionTokens: MentionToken[] = [], options: MarkdownOptions = {}): React.ReactNode[] {
  const lines = text.replace(/\r\n/g, '\n').split('\n')
  const blocks: React.ReactNode[] = []
  let i = 0

  while (i < lines.length) {
    const line = lines[i]
    const fenceMatch = line.match(/^```([A-Za-z0-9_-]+)?\s*(.*)$/)
    if (fenceMatch) {
      const language = fenceMatch[1] || ''
      const firstLineCode = fenceMatch[2] || ''
      const codeLines: string[] = []

      if (firstLineCode.endsWith('```')) {
        codeLines.push(firstLineCode.slice(0, -3).trimEnd())
        i += 1
      } else {
        if (firstLineCode) codeLines.push(firstLineCode)
        i += 1
        while (i < lines.length && !lines[i].startsWith('```')) {
          codeLines.push(lines[i])
          i += 1
        }
        if (i < lines.length) i += 1
      }

      blocks.push(<CodeBlock key={`${keyPrefix}-code-${i}`} code={codeLines.join('\n')} language={language} />)
      continue
    }

    const headingMatch = line.match(/^(#{1,6})\s+(.+)$/)
    if (headingMatch) {
      const level = headingMatch[1].length
      blocks.push(
        <div
          key={`${keyPrefix}-heading-${i}`}
          role="heading"
          aria-level={level}
          className="mt-1 text-base leading-6 font-bold text-foreground data-[level=1]:text-2xl data-[level=1]:leading-8 data-[level=2]:text-xl data-[level=2]:leading-7 data-[level=3]:text-lg"
          data-level={level}
        >
          {renderMarkdownText(headingMatch[2], `${keyPrefix}-heading-${i}`, mentionTokens, options)}
        </div>,
      )
      i += 1
      continue
    }

    if (line.trim() === '') {
      blocks.push(<div key={`${keyPrefix}-blank-${i}`} className="h-5" />)
      i += 1
      continue
    }

    const headers = tableCells(line)
    const separator = tableCells(lines[i + 1] || '')
    if (headers && separator && headers.length === separator.length && separator.every((cell) => /^:?-{3,}:?$/.test(cell))) {
      const start = i
      i += 2
      const rows: string[][] = []
      while (i < lines.length) {
        const cells = tableCells(lines[i])
        if (!cells) break
        rows.push(cells)
        i += 1
      }
      const align = (index: number) => separator[index].startsWith(':') && separator[index].endsWith(':')
        ? 'center'
        : separator[index].endsWith(':') ? 'right' : 'left'
      blocks.push(
        <div key={`${keyPrefix}-table-${start}`} className="my-2 max-w-full overflow-x-auto">
          <table className="min-w-full border-collapse text-[0.8125rem]">
            <thead><tr>{headers.map((cell, index) => <th key={index} data-align={align(index)} className="border-b border-border px-3 py-1.5 text-left font-semibold data-[align=center]:text-center data-[align=right]:text-right">{renderMarkdownText(cell, `${keyPrefix}-th-${start}-${index}`, mentionTokens, options)}</th>)}</tr></thead>
            <tbody>{rows.map((row, rowIndex) => <tr key={rowIndex}>{headers.map((_, index) => <td key={index} data-align={align(index)} className="border-b border-border/50 px-3 py-1.5 text-left align-top data-[align=center]:text-center data-[align=right]:text-right">{renderMarkdownText(row[index] || '', `${keyPrefix}-td-${start}-${rowIndex}-${index}`, mentionTokens, options)}</td>)}</tr>)}</tbody>
          </table>
        </div>,
      )
      continue
    }

    if (/^ {0,3}(?:(?:\*\s*){3,}|(?:-\s*){3,}|(?:_\s*){3,})$/.test(line)) {
      blocks.push(<hr key={`${keyPrefix}-rule-${i}`} className="my-3 border-border" />)
      i += 1
      continue
    }

    const restQuote = line.match(/^>>>(?: (.*))?$/)
    if (restQuote || /^>\s?(.*)$/.test(line)) {
      const quoteLines: string[] = []
      if (restQuote) {
        // `>>>` quotes all that is left, as in Discord
        quoteLines.push(...(restQuote[1] === undefined ? [] : [restQuote[1]]), ...lines.slice(i + 1))
        i = lines.length
      }
      while (i < lines.length) {
        const itemMatch = lines[i].match(/^>\s?(.*)$/)
        if (!itemMatch) break
        quoteLines.push(itemMatch[1])
        i += 1
      }
      blocks.push(
        <blockquote key={`${keyPrefix}-quote-${i}`} className="border-l-4 border-muted-foreground/40 pl-3 text-foreground/85">
          {quoteLines.map((quoteLine, index) => (
            <p key={`${keyPrefix}-quote-${i}-${index}`} className="min-h-5">
              {renderMarkdownText(quoteLine, `${keyPrefix}-quote-${i}-${index}`, mentionTokens, options)}
            </p>
          ))}
        </blockquote>,
      )
      continue
    }

    // before the list rule: `-# small` would be the list item "# small"
    const subtextMatch = line.match(/^-# (.+)$/)
    if (subtextMatch) {
      blocks.push(
        <p key={`${keyPrefix}-subtext-${i}`} data-slot="subtext" className="text-xs text-muted-foreground">
          {renderMarkdownText(subtextMatch[1], `${keyPrefix}-subtext-${i}`, mentionTokens, options)}
        </p>,
      )
      i += 1
      continue
    }

    if (listItem(line)) {
      const list = renderList(lines, i, keyPrefix, mentionTokens, options)
      blocks.push(list.node)
      i = list.next
      continue
    }

    blocks.push(
      <p key={`${keyPrefix}-p-${i}`} className="min-h-5">
        {renderMarkdownText(line, `${keyPrefix}-p-${i}`, mentionTokens, options)}
      </p>,
    )
    i += 1
  }

  return blocks
}
