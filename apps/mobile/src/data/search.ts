import type { SearchItem, TextRange } from '@orbit/api/generated/types.gen'
import type { SearchScope } from '@orbit/api/searchScopes'
import type { Href } from 'expo-router'

import type { IconName } from '../ui'

/** Where a result opens in the app; `null` for a person (a sheet offers to message them). */
export function itemHref(item: SearchItem): Href | null {
  switch (item.kind) {
    case 'task': return `/tasks/${item.id}`
    case 'task_comment': return `/tasks/${item.task_id}`
    case 'project': return `/tasks?project=${encodeURIComponent(item.id)}`
    case 'pull': {
      const [owner, repo] = item.repository.split('/')
      return owner && repo ? `/pulls/${owner}/${repo}/${item.number}` : null
    }
    case 'page': return `/docs/${item.id}`
    case 'page_comment': return `/docs/${item.page_id}`
    case 'conversation': return `/chat/${item.id}`
    case 'message':
      return item.message.thread_root_id ? `/chat/thread/${item.message.thread_root_id}?message=${encodeURIComponent(item.message.id)}` : `/chat/${item.conversation_id}?message=${encodeURIComponent(item.message.id)}`
    case 'mail': return `/mail/${item.id}`
    case 'person': return null
  }
}

/** The tab a result belongs to. */
export function itemScope(item: SearchItem): SearchScope {
  switch (item.kind) {
    case 'task': case 'task_comment': case 'project': case 'pull': return 'tasks'
    case 'page': case 'page_comment': return 'docs'
    case 'conversation': case 'message': return 'chat'
    case 'mail': return 'mail'
    case 'person': return 'people'
  }
}

export function itemKey(item: SearchItem): string {
  switch (item.kind) {
    case 'message': return `message:${item.message.id}`
    case 'task_comment': case 'page_comment': return `${item.kind}:${item.comment_id}`
    case 'pull': return `pull:${item.repository}#${item.number}`
    default: return `${item.kind}:${item.id}`
  }
}

/** One row: the same columns for every kind (icon, title over an optional detail, meta at the right edge). */
export interface Row {
  icon: IconName
  title: string
  titleRanges?: readonly (readonly [number, number])[]
  detail?: string
  detailRanges?: readonly (readonly [number, number])[]
  meta: string
}

/** A mail passage without the message it replies to (from "On <date>, <name> wrote:" on), as on the web. */
function withoutQuotedReply(text: string): string {
  const cut = text.search(/\s(?:On\s.{4,160}?\swrote:|-{3,}\s*Original Message)/)
  return (cut > 0 ? text.slice(0, cut) : text).trim()
}

const ranges = (list: readonly TextRange[] | undefined) => (list ?? []).map((range) => [range.start, range.end] as const)

export function rowOf(item: SearchItem, names: { person: (id: string | null | undefined) => string; channel: (id: string) => string; decode: (body: string) => string }): Row {
  switch (item.kind) {
    case 'task':
      // the ID names the project too
      return { icon: 'tasks', title: item.title, titleRanges: ranges(item.title_highlights), detail: item.snippet || undefined, detailRanges: ranges(item.snippet_highlights), meta: item.number ? `${item.project_key}-${item.number}` : item.project_name }
    case 'task_comment':
      return { icon: 'comment', title: item.task_title, detail: `${names.person(item.author_id)}: ${item.snippet}`, meta: item.number ? `${item.project_key}-${item.number}` : 'Comment' }
    case 'project':
      return { icon: 'kanban', title: item.name, titleRanges: ranges(item.title_highlights), meta: `Project ${item.project_key}` }
    case 'pull':
      return { icon: 'code', title: item.title, titleRanges: ranges(item.title_highlights), meta: `${item.repository} #${item.number}` }
    case 'page':
      return { icon: 'docs', title: item.title || 'Untitled', titleRanges: item.title ? ranges(item.title_highlights) : [], detail: item.snippet || undefined, detailRanges: ranges(item.snippet_highlights), meta: item.database_title !== null ? `Row · ${item.database_title || 'Untitled'}` : item.private ? 'Private' : '' }
    case 'page_comment':
      return { icon: 'comment', title: item.page_title || 'Untitled', detail: `${names.person(item.author_id)}: ${item.snippet}`, meta: 'Comment' }
    case 'conversation':
      return { icon: item.name ? 'hashtag' : 'user', title: item.name || item.member_names.join(', '), detail: item.topic || undefined, meta: item.name ? 'Channel' : 'Direct message' }
    case 'message': {
      const body = names.decode(item.message.body)
      return { icon: 'chat', title: body, titleRanges: body === item.message.body ? item.ranges.map(([start = 0, end = 0]) => [start, end] as const) : [], meta: [names.channel(item.conversation_id), names.person(item.message.author_id)].filter(Boolean).join(' · ') }
    }
    case 'mail': {
      // the sender leads the passage, as a comment's author does
      const sender = item.from[0]?.name || item.from[0]?.address || 'Unknown sender'
      const passage = withoutQuotedReply(item.snippet)
      return { icon: 'mail', title: item.subject || '(no subject)', detail: passage ? `${sender}: ${passage}` : sender, meta: new Date(item.last_message_at).toLocaleDateString(undefined, { month: 'short', day: 'numeric' }) }
    }
    case 'person':
      return { icon: 'user', title: item.display_name, titleRanges: ranges(item.title_highlights), detail: item.title ?? undefined, meta: item.email }
  }
}
