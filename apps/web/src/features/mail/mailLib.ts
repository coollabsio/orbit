import type { IconComponent } from 'reicon-react'
import { Archive, Clock, DirectboxSend, DirectInbox, Edit, Send, ShieldCross, Trash } from 'reicon-react'
import type { MailAttachmentView, MailFolder, MailPerson, MailThreadSummary } from '@orbit/api/generated/types.gen'
import { ApiProblem } from '@orbit/api/problem'
import type { Attachment } from '@/lib/attachmentLib'
import type { ThreadFilter } from './api/keys'

/** The folders that are not thread lists: they read the drafts or the outbound queue. */
export type SendFolder = 'drafts' | 'sent' | 'scheduled' | 'outbox'
/** Every folder of the rail. */
export type ListFolder = MailFolder | SendFolder

export const FOLDERS: ReadonlyArray<{ folder: ListFolder; label: string; icon: IconComponent }> = [
  { folder: 'inbox', label: 'Inbox', icon: DirectInbox },
  { folder: 'drafts', label: 'Drafts', icon: Edit },
  { folder: 'sent', label: 'Sent', icon: Send },
  { folder: 'scheduled', label: 'Scheduled', icon: Clock },
  { folder: 'outbox', label: 'Outbox', icon: DirectboxSend },
  { folder: 'archive', label: 'Archive', icon: Archive },
  { folder: 'spam', label: 'Spam', icon: ShieldCross },
  { folder: 'trash', label: 'Trash', icon: Trash },
]

/** The folders of the rail after the inbox: the Outbox only while something waits in it or failed (§9.1 U11). */
export const railFolders = (showOutbox: boolean) => FOLDERS.slice(1).filter(({ folder }) => showOutbox || folder !== 'outbox')

const FOLDER_NAMES = new Set<string>(FOLDERS.map(({ folder }) => folder))
const SEND_FOLDERS = new Set<string>(['drafts', 'sent', 'scheduled', 'outbox'])
export const isSendFolder = (folder: ListFolder): folder is SendFolder => SEND_FOLDERS.has(folder)
const isFolder = (value: string | undefined): value is ListFolder => value !== undefined && FOLDER_NAMES.has(value)

export const folderLabel = (folder: ListFolder) => FOLDERS.find((entry) => entry.folder === folder)?.label ?? folder

/** What the thread list shows. A folder without `mailboxId` is the folder of every mailbox the user reads. */
export type MailView =
  | { kind: 'folder'; folder: ListFolder; mailboxId?: string }
  | { kind: 'label'; labelId: string }
  | { kind: 'starred' }
  | { kind: 'search' }

export interface MailRoute {
  view: MailView
  threadId: string | null
}

/**
 * The view and open thread of a path below `/mail` (the route's splat): `` (the inbox of all mailboxes), `archive`,
 * `<mailbox>/<folder>`, `label/<id>`, `starred`, `search` (with `?q=`), each optionally followed by `t/<thread>`.
 * `null` for anything else.
 */
export function parseMailPath(splat: string): MailRoute | null {
  const parts = splat.split('/').filter(Boolean)
  let threadId: string | null = null
  if (parts.length >= 2 && parts[parts.length - 2] === 't') {
    threadId = parts[parts.length - 1]
    parts.length -= 2
  }
  const [first, second] = parts
  let view: MailView | null = null
  if (parts.length === 0) view = { kind: 'folder', folder: 'inbox' }
  else if (parts.length === 1 && isFolder(first)) view = { kind: 'folder', folder: first }
  else if (parts.length === 1 && first === 'starred') view = { kind: 'starred' }
  else if (parts.length === 1 && first === 'search') view = { kind: 'search' }
  else if (parts.length === 2 && first === 'label') view = { kind: 'label', labelId: second }
  else if (parts.length === 2 && isFolder(second)) view = { kind: 'folder', folder: second, mailboxId: first }
  return view ? { view, threadId } : null
}

/** The path of a view, without the search query. */
export function mailViewPath(view: MailView): string {
  switch (view.kind) {
    case 'folder':
      if (view.mailboxId) return `/mail/${encodeURIComponent(view.mailboxId)}/${view.folder}`
      return view.folder === 'inbox' ? '/mail' : `/mail/${view.folder}`
    case 'label':
      return `/mail/label/${encodeURIComponent(view.labelId)}`
    case 'starred':
      return '/mail/starred'
    case 'search':
      return '/mail/search'
  }
}

/** The path of a thread opened from a view. */
export const mailThreadPath = (view: MailView, threadId: string) => `${mailViewPath(view)}/t/${encodeURIComponent(threadId)}`

/** A key per view, so the page state (selection, focus) starts over in another view. */
export const mailViewKey = (view: MailView) => mailViewPath(view)

/** The thread list query of a view; `null` for a search or a drafts/scheduled/outbox folder, which have their own queries. */
export function threadFilterOf(view: MailView): ThreadFilter | null {
  switch (view.kind) {
    case 'folder':
      if (view.folder === 'sent') return view.mailboxId ? { mailboxId: view.mailboxId, sent: true } : { sent: true }
      if (isSendFolder(view.folder)) return null
      return view.mailboxId ? { mailboxId: view.mailboxId, folder: view.folder } : { folder: view.folder }
    case 'label':
      return { labelId: view.labelId }
    case 'starred':
      return { starred: true }
    case 'search':
      return null
  }
}

/** The height limits of a message frame, in pixels. */
export const FRAME_MIN_HEIGHT = 80
export const FRAME_MAX_HEIGHT = 20_000

/**
 * The height a message frame asks for, or `null` when the event is not from that frame or carries no finite number
 * as `orbitMailHeight`. Every page and frame can post to the app window; only the frame's own window counts.
 */
export function frameHeight(event: { source: unknown; data: unknown }, frameWindow: unknown): number | null {
  if (frameWindow == null || event.source !== frameWindow) return null
  const data = event.data
  if (!data || typeof data !== 'object') return null
  const height = (data as Record<string, unknown>).orbitMailHeight
  if (typeof height !== 'number' || !Number.isFinite(height)) return null
  return Math.min(FRAME_MAX_HEIGHT, Math.max(FRAME_MIN_HEIGHT, Math.ceil(height)))
}

/** What a message frame posts: its height, and whether the mail is plain (no text or background colours of its own, or a dark design: it follows the app theme). */
export interface FrameMessage {
  height: number
  plain: boolean
  /** Remote images the view removed (they load with **Load images**); `null` from a frame that does not say. */
  blocked: number | null
  /** The theme the frame shows; `null` before the app's theme reached it. */
  theme: 'dark' | 'light' | null
}

/**
 * A message frame's post (`{orbitMailHeight, orbitMailPlain}`), with the same checks as {@link frameHeight}, or
 * `null`. Only `orbitMailPlain: true` makes it plain.
 */
export function frameMessage(event: { source: unknown; data: unknown }, frameWindow: unknown): FrameMessage | null {
  const height = frameHeight(event, frameWindow)
  if (height === null) return null
  const data = event.data as Record<string, unknown>
  const blocked = data.orbitMailBlocked
  return {
    height,
    plain: data.orbitMailPlain === true,
    blocked: typeof blocked === 'number' && Number.isInteger(blocked) && blocked >= 0 ? blocked : null,
    theme: data.orbitMailTheme === 'dark' || data.orbitMailTheme === 'light' ? data.orbitMailTheme : null,
  }
}

/**
 * The message that gives a plain message frame the app theme and the colour of the page behind it (posted with
 * target `*`: the frame's origin is opaque). The frame paints that colour itself: a frame's own page is not
 * transparent in every browser.
 */
export const frameThemeMessage = (theme: 'dark' | 'light', background?: string | null) =>
  background ? { orbitMailTheme: theme, orbitMailBackground: background } : { orbitMailTheme: theme }

const TRANSPARENT = /^(transparent|rgba\([^)]*,\s*0\)|rgb\([^)]*\/\s*0\))$/

/** The first background colour that is not transparent, from `element` up through its parents (`null` without one). */
export function backgroundBehind(element: Element | null, colorOf: (element: Element) => string): string | null {
  for (let node = element; node; node = node.parentElement) {
    const color = colorOf(node).trim()
    if (color && !TRANSPARENT.test(color)) return color
  }
  return null
}

export interface SearchSuggestion {
  /** What the list shows. */
  label: string
  /** The whole query after picking it. */
  query: string
  /** What the operator finds, for the list an empty box shows. */
  hint?: string
}

const OPERATORS = ['from', 'to', 'subject', 'label', 'in', 'is', 'has', 'before', 'after'] as const
const OPERATOR_VALUES: Partial<Record<(typeof OPERATORS)[number], readonly string[]>> = {
  in: FOLDERS.map(({ folder }) => folder),
  is: ['unread', 'starred'],
  has: ['attachment'],
}
const MAX_SUGGESTIONS = 8
/** The operators an empty box offers, with what each finds. */
const OPERATOR_HELP: readonly (readonly [string, string])[] = [
  ['from:', 'Sent by a person or address'],
  ['to:', 'Sent to a person or address'],
  ['subject:', 'Words in the subject'],
  ['has:attachment', 'With a file attached'],
  ['is:unread', 'Not read yet'],
  ['is:starred', 'Starred'],
  ['label:', 'With a label'],
  ['in:', 'In a folder, such as in:archive'],
  ['after:', 'After a day, as 2026-11-30'],
  ['before:', 'Before a day, as 2026-11-30'],
]

const quoted = (value: string) => (/\s/.test(value) ? `"${value}"` : value)

/**
 * Completions for the word being typed (the last one): an operator name (`fr` → `from:`), or a value of the
 * operator (`in:ar` → `in:archive`, `label:` → the label names, `from:` → the known senders). Picking one keeps the
 * rest of the query.
 */
export function searchSuggestions(query: string, known: { labels: readonly string[]; people: readonly string[] }): SearchSuggestion[] {
  // the last word starts after the last space outside quotes
  let start = 0
  let open = false
  for (let index = 0; index < query.length; index += 1) {
    if (query[index] === '"') open = !open
    else if (!open && /\s/.test(query[index])) start = index + 1
  }
  const head = query.slice(0, start)
  const word = query.slice(start)
  // an empty box: what the operators find, so they need not be learned elsewhere
  if (!query.trim()) return OPERATOR_HELP.map(([label, hint]) => ({ label, hint, query: label.endsWith(':') ? label : `${label} ` }))
  if (!word) return []
  const colon = word.indexOf(':')
  if (colon < 0) {
    const typed = word.toLowerCase()
    return OPERATORS.filter((name) => name.startsWith(typed)).map((name) => ({ label: `${name}:`, query: `${head}${name}:` }))
  }
  const operator = word.slice(0, colon).toLowerCase() as (typeof OPERATORS)[number]
  if (!OPERATORS.includes(operator)) return []
  const typed = word.slice(colon + 1).replace(/^"/, '').replace(/"$/, '').toLowerCase()
  const values =
    OPERATOR_VALUES[operator] ?? (operator === 'label' ? known.labels : operator === 'from' || operator === 'to' ? known.people : [])
  return [...new Set(values)]
    .filter((value) => value.toLowerCase().startsWith(typed) && value.toLowerCase() !== typed)
    .slice(0, MAX_SUGGESTIONS)
    .map((value) => ({ label: `${operator}:${quoted(value)}`, query: `${head}${operator}:${quoted(value)} ` }))
}

/** A person's display name, else their address. */
export const personName = (person: MailPerson | null | undefined) => person?.name?.trim() || person?.address || 'Unknown sender'

/** The senders of a list row: first names when there are several. */
export function threadSenders(thread: Pick<MailThreadSummary, 'from'>): string {
  if (thread.from.length <= 1) return personName(thread.from[0])
  return thread.from.map((person) => personName(person).split(/\s+/)[0]).join(', ')
}

/** The Sent list's row: the recipients of the newest message sent ("To: ana@x.test, bob@x.test +3"), else the senders. */
export function sentRecipients(thread: Pick<MailThreadSummary, 'sent_to' | 'sent_to_more' | 'from'>): string {
  if (thread.sent_to.length === 0) return threadSenders(thread)
  return `To: ${thread.sent_to.join(', ')}${thread.sent_to_more > 0 ? ` +${thread.sent_to_more}` : ''}`
}

/** The first line of text, for a collapsed message. */
export const firstLine = (text: string) => text.split('\n').find((line) => line.trim() !== '')?.trim() ?? ''

/** The image types the attachment route shows inline (no SVG). */
const INLINE_IMAGES = new Set(['image/png', 'image/jpeg', 'image/gif', 'image/webp', 'image/avif'])

/** A mail attachment for the shared attachment list: images open in the viewer, everything else downloads. */
export function mailAttachment(workspaceId: string, attachment: MailAttachmentView): Attachment {
  const url = `/api/v1/workspaces/${encodeURIComponent(workspaceId)}/mail/attachments/${encodeURIComponent(attachment.id)}`
  const image = INLINE_IMAGES.has(attachment.content_type)
  return {
    id: attachment.id,
    fileName: attachment.filename?.trim() || 'attachment',
    // a type the route will not show inline must not reach an <img>; a PDF opens in the viewer (pdf.js, no scripts)
    mimeType: image || attachment.content_type === 'application/pdf' ? attachment.content_type : 'application/octet-stream',
    fileSize: attachment.size,
    url: image ? `${url}?inline=1` : url,
  }
}

/** The original message (`.eml`) download. */
export const rawMessageUrl = (workspaceId: string, messageId: string) =>
  `/api/v1/workspaces/${encodeURIComponent(workspaceId)}/mail/messages/${encodeURIComponent(messageId)}/raw`

/** The server's explanation of a failed request, else `fallback`. */
export const problemText = (error: unknown, fallback: string) => (error instanceof ApiProblem && error.detail ? error.detail : fallback)

/** The fields of a draft the user edits. */
const DRAFT_TEXT_FIELDS = ['subject', 'body_html', 'to', 'cc', 'bcc', 'from_address_id', 'mode'] as const
export interface DraftText {
  subject?: string
  body_html?: string
  to?: string[]
  cc?: string[]
  bcc?: string[]
  from_address_id?: string
  mode?: string
}

/**
 * A save came back 409 `draft_conflict`: someone saved a newer version. The server copy replaces the draft, and the
 * text the user had not saved waits in `restore` (the "Restore my text" banner), `null` when it equals the server's.
 */
export function applyDraftConflict<T extends DraftText>(local: DraftText & { version?: number }, server: T): { draft: T; restore: DraftText | null } {
  const restore: DraftText = {}
  let differs = false
  for (const field of DRAFT_TEXT_FIELDS) {
    const mine = local[field]
    if (mine === undefined) continue
    ;(restore as Record<string, unknown>)[field] = mine
    if (JSON.stringify(mine) !== JSON.stringify(server[field])) differs = true
  }
  return { draft: server, restore: differs ? restore : null }
}

/** The current draft a 409 `draft_conflict` carries in `conflict.current`, else `null`. */
export function conflictDraft<T>(error: unknown): T | null {
  if (!(error instanceof ApiProblem) || error.status !== 409 || error.code !== 'draft_conflict') return null
  const current = (error.problem.conflict as { current?: unknown } | null | undefined)?.current
  return current && typeof current === 'object' ? (current as T) : null
}

/**
 * The message a 409 `draft_sending` names: the reply of that thread is held for sending (undo time, scheduled, or a
 * hold), so no draft can open until it is undone. `null` for any other error. Read untyped: the generated `Problem`
 * lacks `outbound_id`.
 */
export function sendingOutboundId(error: unknown): string | null {
  if (!(error instanceof ApiProblem) || error.status !== 409 || error.code !== 'draft_sending') return null
  const id = (error.problem as { outbound_id?: unknown }).outbound_id
  return typeof id === 'string' && id !== '' ? id : null
}

// ---------------------------------------------------------------- list and reading pane

/** The date group of a list row, by the local day: Today, Yesterday, This week (last 7 days), else the month. */
export function dateGroup(iso: string, now: Date = new Date()): string {
  const day = (date: Date) => new Date(date.getFullYear(), date.getMonth(), date.getDate()).getTime()
  const date = new Date(iso)
  const days = Math.round((day(now) - day(date)) / 86_400_000)
  if (days <= 0) return 'Today'
  if (days === 1) return 'Yesterday'
  if (days < 7) return 'This week'
  const sameYear = date.getFullYear() === now.getFullYear()
  return date.toLocaleDateString(undefined, sameYear ? { month: 'long' } : { month: 'long', year: 'numeric' })
}

/** The thread list with a header row before each new date group (`sentView`: by the time sent). */
export type ListEntry = { kind: 'group'; label: string } | { kind: 'thread'; thread: MailThreadSummary }

export function groupThreads(threads: MailThreadSummary[], sentView = false, now: Date = new Date()): ListEntry[] {
  const entries: ListEntry[] = []
  let current: string | null = null
  for (const thread of threads) {
    const label = dateGroup((sentView && thread.last_sent_at) || thread.last_message_at, now)
    if (label !== current) {
      entries.push({ kind: 'group', label })
      current = label
    }
    entries.push({ kind: 'thread', thread })
  }
  return entries
}

/**
 * The **Unread** list with the rows opened since it was switched on: they stay (as read) until the view changes, so a
 * row does not vanish under the pointer when it is read. Newest first, as the list (`sentView`: by the time sent).
 */
export function withKept(list: MailThreadSummary[], kept: ReadonlyMap<string, MailThreadSummary>, sentView = false): MailThreadSummary[] {
  const shown = new Set(list.map((thread) => thread.id))
  const extra = [...kept.values()].filter((thread) => !shown.has(thread.id))
  if (extra.length === 0) return list
  const time = (thread: MailThreadSummary) => (sentView && thread.last_sent_at) || thread.last_message_at
  return [...list, ...extra].sort((a, b) => time(b).localeCompare(time(a)))
}

/** A stable avatar colour for a mail address that is not a member's: the same sender always gets the same hue. */
export function senderColor(address: string | null | undefined): string {
  let hash = 0
  for (const character of (address ?? '').toLowerCase()) hash = (hash * 31 + character.charCodeAt(0)) >>> 0
  return `oklch(0.68 0.13 ${hash % 360})`
}

/**
 * A plain-text body without its trailing quote: the `>` lines at the end and the "… wrote:" line before them (a
 * short line that ends with a colon). `quote` is `null` when there is none, or when nothing else would stay.
 */
export function splitTextQuote(text: string): { body: string; quote: string | null } {
  const lines = text.split('\n')
  const blank = (line: string) => line.trim() === ''
  let end = lines.length
  while (end > 0 && blank(lines[end - 1])) end -= 1
  let start = end
  while (start > 0 && (lines[start - 1].trimStart().startsWith('>') || blank(lines[start - 1]))) start -= 1
  while (start < end && blank(lines[start])) start += 1
  if (start === end) return { body: text, quote: null }
  let intro = start
  while (intro > 0 && blank(lines[intro - 1])) intro -= 1
  const before = intro > 0 ? lines[intro - 1].trim() : ''
  const fold = before.endsWith(':') && before.length < 200 ? intro - 1 : start
  if (!lines.slice(0, fold).some((line) => !blank(line))) return { body: text, quote: null }
  return { body: lines.slice(0, fold).join('\n').trimEnd(), quote: lines.slice(fold, end).join('\n') }
}

/** Messages shown before a fold: the first one, and after the fold the last two. Threads of 5 or more fold. */
const FOLD_FROM = 5

/** The `[start, end)` indices of a long thread's middle messages that fold into "N more messages", or `null`. */
export function foldedRange(count: number): [number, number] | null {
  return count >= FOLD_FROM ? [1, count - 2] : null
}

/**
 * The words of a search that the text itself must hold, for marking them in the results: plain words and quoted
 * phrases, and a `subject:` value. As the server's `ParseQuery`, only a filter it applies (`from:sam`, `is:unread`)
 * leaves the text; an unknown operator (`foo:report`), a value that does not fit (`in:nowhere`) and a `-` stay words.
 */
export function searchTerms(query: string): string[] {
  const terms: string[] = []
  for (const token of query.match(/(?:"[^"]*"?|[^\s"])+/g) ?? []) {
    const colon = token.indexOf(':')
    if (colon >= 0) {
      const operator = token.slice(0, colon).toLowerCase()
      const raw = token.slice(colon + 1)
      if (isMailFilter(operator, raw.replace(/^"+|"+$/g, '').trim())) {
        if (operator === 'subject') terms.push(...textTerms(raw))
        continue
      }
    }
    terms.push(...textTerms(token))
  }
  return terms
}

/** Whether the server applies `operator:value` as a filter (its `apply`). */
function isMailFilter(operator: string, value: string): boolean {
  if (!value) return false
  switch (operator) {
    case 'from': case 'to': case 'subject': case 'label': return true
    case 'in': return /^(inbox|archive|spam|trash)$/i.test(value)
    case 'is': return /^(unread|starred)$/i.test(value)
    case 'has': return /^attachment$/i.test(value)
    case 'before': case 'after': return isDay(value)
    default: return false
  }
}

/** A real `YYYY-MM-DD` day (month and day of one or two digits). */
function isDay(value: string): boolean {
  const parts = /^([+-]?\d+)-(\d{1,2})-(\d{1,2})$/.exec(value)
  if (!parts) return false
  const [year, month, day] = parts.slice(1).map(Number)
  const date = new Date(0)
  date.setUTCFullYear(year, month - 1, day)
  return date.getUTCFullYear() === year && date.getUTCMonth() === month - 1 && date.getUTCDate() === day
}

/** The quoted phrases of a text token, and its other words (split at anything not a letter or digit). */
function textTerms(token: string): string[] {
  return token
    .split('"')
    .flatMap((part, index) => (index % 2 === 1 ? [part.trim()] : part.split(/[^\p{L}\p{N}]+/u)))
    .filter((term) => term.length >= 2)
}

/**
 * A search word cut to its stem, roughly as the server's English stemmer does (`budgets` → `budget`, `invited` →
 * `invit`), so the marker finds the word forms the search found. A phrase stays as typed.
 */
function termStem(term: string): string {
  if (/\s/.test(term)) return term
  for (const [suffix, keep] of [['ies', 4], ['ing', 4], ['es', 4], ['ed', 4], ['s', 3], ['e', 3]] as const) {
    if (term.length - suffix.length >= keep && term.toLowerCase().endsWith(suffix)) return term.slice(0, -suffix.length)
  }
  return term
}

/** One character in lower case without diacritics, as the search index folds it (`É` → `e`). */
const foldChar = (character: string) => character.normalize('NFD').replace(/\p{M}/gu, '').toLowerCase()
const foldText = (text: string) => Array.from(text, foldChar).join('')

/**
 * `text` folded as the index folds it, with where in `text` the character of each folded unit starts and ends. A
 * character that folds to nothing (a separate accent) joins the character before it.
 */
function foldWithOffsets(text: string): { folded: string; starts: number[]; ends: number[] } {
  let folded = ''
  const starts: number[] = []
  const ends: number[] = []
  let at = 0
  for (const character of text) {
    const end = at + character.length
    const part = foldChar(character)
    if (part === '' && ends.length > 0) ends[ends.length - 1] = end
    for (let index = 0; index < part.length; index += 1) {
      starts.push(at)
      ends.push(end)
    }
    folded += part
    at = end
  }
  return { folded, starts, ends }
}

/**
 * `text` cut into the parts that start with a search term and the rest. A term matches at the start of a word and
 * runs to the word's end. A word is cut to its stem first, so `reports` marks `report` and `reporting` too, as the search finds them.
 */
export function markTerms(text: string, terms: readonly string[]): { text: string; match: boolean }[] {
  if (terms.length === 0 || !text) return [{ text, match: false }]
  // the index folds diacritics (`cafe` finds `Café`): match the folded text, then mark the original characters
  const escaped = terms
    .map((term) => foldText(termStem(term)))
    .filter(Boolean)
    .map((term) => term.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'))
    .sort((a, b) => b.length - a.length)
  if (escaped.length === 0) return [{ text, match: false }]
  const pattern = new RegExp(`(?<![\\p{L}\\p{N}])(?:${escaped.join('|')})[\\p{L}\\p{N}]*`, 'gu')
  const { folded, starts, ends } = foldWithOffsets(text)
  const parts: { text: string; match: boolean }[] = []
  let last = 0
  for (const found of folded.matchAll(pattern)) {
    const at = starts[found.index ?? 0]
    const end = ends[(found.index ?? 0) + found[0].length - 1]
    if (at > last) parts.push({ text: text.slice(last, at), match: false })
    parts.push({ text: text.slice(at, end), match: true })
    last = end
  }
  if (last < text.length) parts.push({ text: text.slice(last), match: false })
  return parts
}
