// The tabs of ⌘K and the words that pick one, as Arc picks a site: typing `mail:` turns into a Mail chip at once, and
// typing `mail` (or its start, `ma`) offers "Search Mail ⇥", which Tab takes.
import type { SearchSectionKind } from './generated/types.gen'

export type SearchScope = SearchSectionKind

export const SCOPE_LABEL: Record<SearchScope, string> = { tasks: 'Tasks', docs: 'Docs', chat: 'Chat', mail: 'Mail', people: 'People' }

/** The tab order of ⌘K. */
export const SCOPES: readonly SearchScope[] = ['tasks', 'docs', 'chat', 'mail', 'people']

/** Words that pick a tab when typed with a colon (`m:`), any case. */
const KEYWORDS: Record<string, SearchScope> = {
  tasks: 'tasks', task: 'tasks', t: 'tasks',
  docs: 'docs', doc: 'docs', d: 'docs',
  chat: 'chat', c: 'chat',
  mail: 'mail', m: 'mail',
  people: 'people', person: 'people', p: 'people',
}

/**
 * `mail: login` → the Mail tab and `login`: a keyword with a colon at the start of the input picks its tab. `null`
 * when the input does not start that way, or the tab is not available (mail off, guest).
 */
export function takeScope(input: string, available: readonly SearchScope[]): { scope: SearchScope; rest: string } | null {
  const match = /^([a-z]+):\s*/i.exec(input)
  if (!match) return null
  const scope = KEYWORDS[match[1]!.toLowerCase()]
  return scope && available.includes(scope) ? { scope, rest: input.slice(match[0].length) } : null
}

/**
 * The tab a word being typed names: `ma` or `mail` → Mail. One word of two letters or more that starts exactly one
 * tab's name; `null` otherwise (a query of several words searches as text).
 */
export function scopeHint(input: string, available: readonly SearchScope[]): SearchScope | null {
  const word = input.trim().toLowerCase()
  if (word.length < 2 || /\s/.test(word) || input !== input.trimStart()) return null
  const named = available.filter((scope) => SCOPE_LABEL[scope].toLowerCase().startsWith(word))
  return named.length === 1 ? named[0]! : null
}

/** The next tab after `scope` (`null`: All), going back with `backwards`; All comes around between the ends. */
export function nextScope(scope: SearchScope | null, available: readonly SearchScope[], backwards = false): SearchScope | null {
  const order: (SearchScope | null)[] = [null, ...available]
  const index = Math.max(0, order.indexOf(scope))
  const next = (index + (backwards ? order.length - 1 : 1)) % order.length
  return order[next] ?? null
}

/** A tab narrowed to one channel or project: its filter word goes before the typed words. */
export interface ScopeTarget {
  scope: SearchScope
  /** The filter word sent with the query: `in:#general`, `project:<project id>`. */
  token: string
  /** What the chip says: `#general`, `Engineering`. */
  label: string
}

/**
 * A filter value, quoted when it has a space; `null` for a value with a `"`: the search has no escape for it, so the
 * filter would take the words typed after it.
 */
const filterValue = (value: string): string | null => (value.includes('"') ? null : /\s/.test(value) ? `"${value}"` : value)

/**
 * The channel or project a word being typed names, for Tab: `#gen` → the chat tab in `#general`; `eng` or `ENG` →
 * the tasks tab in that project (by its key, or the first two letters or more of its name). `null` unless exactly one matches, or the
 * input is more than one word.
 */
export function targetHint(
  input: string,
  available: readonly SearchScope[],
  channels: readonly { name: string }[],
  projects: readonly { id: string; key: string; name: string }[],
): ScopeTarget | null {
  const word = input.trim().toLowerCase()
  if (!word || /\s/.test(word) || input !== input.trimStart()) return null
  if (word.startsWith('#')) {
    const name = word.slice(1)
    if (!name || !available.includes('chat')) return null
    const named = channels.filter((channel) => channel.name.toLowerCase().startsWith(name))
    const channel = named.find((one) => one.name.toLowerCase() === name) ?? (named.length === 1 ? named[0] : undefined)
    const value = channel && filterValue(`#${channel.name}`)
    return channel && value ? { scope: 'chat', token: `in:${value}`, label: `#${channel.name}` } : null
  }
  if (!available.includes('tasks')) return null
  // a key can be one letter (`X`); a name's start needs two
  const named = projects.filter((project) => project.key.toLowerCase() === word || (word.length >= 2 && project.name.toLowerCase().startsWith(word)))
  const project = named.find((one) => one.key.toLowerCase() === word) ?? (named.length === 1 ? named[0] : undefined)
  // the id, not the key: the server also matches a key filter against names, and another project may be named ENG
  return project ? { scope: 'tasks', token: `project:${project.id}`, label: project.name } : null
}

/** The query sent for `typed` in a tab narrowed to `target`. */
export function targetQuery(target: ScopeTarget | null, typed: string): string {
  const words = typed.trim()
  return target ? `${target.token} ${words}`.trim() : words
}

/** The longest query the server takes, in code points (`GET /search` and `/search/task-ids`). */
export const MAX_QUERY_CHARS = 200

/** `typed` trimmed and cut to the server's limit by code point, so a cut never splits an emoji's surrogate pair. */
export function searchText(typed: string): string {
  return Array.from(typed.trim()).slice(0, MAX_QUERY_CHARS).join('')
}
