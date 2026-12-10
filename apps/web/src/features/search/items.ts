// What ⌘K does with a search result: its key in the list, where it opens, and the words of its row.
import type { SearchItem, SearchSectionKind } from '@orbit/api/generated/types.gen'
import { conversationPath, messagePath } from '@/features/chat/chatRoutes'
import { withPull } from '@/features/pulls/lib/overlay'
import { formatTaskIdentifier, taskPath } from '@/lib/taskLinks'

/** A key unique among all results of an answer. */
export function itemKey(item: SearchItem): string {
  switch (item.kind) {
    case 'task': return `task:${item.id}`
    case 'task_comment': return `task_comment:${item.comment_id}`
    case 'project': return `project:${item.id}`
    case 'pull': return `pull:${item.repository}#${item.number}`
    case 'page': return `page:${item.id}`
    case 'page_comment': return `page_comment:${item.comment_id}`
    case 'conversation': return `conversation:${item.id}`
    case 'message': return `message:${item.message.id}`
    case 'mail': return `mail:${item.id}`
    case 'person': return `person:${item.id}`
  }
}

/** The tab a result belongs to. */
export function itemSection(item: SearchItem): SearchSectionKind {
  switch (item.kind) {
    case 'task': case 'task_comment': case 'project': case 'pull': return 'tasks'
    case 'page': case 'page_comment': return 'docs'
    case 'conversation': case 'message': return 'chat'
    case 'mail': return 'mail'
    case 'person': return 'people'
  }
}

/** A task's identifier (`ENG-12`), or nothing for an older task without a number. */
/**
 * A mail passage without the message it replies to: the text from the first "On <date>, <name> wrote:" or
 * "-----Original Message-----" on. A passage that is all quote stays as it is.
 */
export function withoutQuotedReply(text: string): string {
  const cut = text.search(/\s(?:On\s.{4,160}?\swrote:|-{3,}\s*Original Message)/)
  return (cut > 0 ? text.slice(0, cut) : text).trim()
}

export function identifierOf(projectKey: string, number: number | null): string {
  return number ? formatTaskIdentifier(projectKey, number) : ''
}

/**
 * Where a result opens; `here` is the current location, which a pull request opens over. `null` for a person, whom
 * the palette messages instead.
 */
export function itemPath(item: SearchItem, here: { pathname: string; search: string }): string | null {
  switch (item.kind) {
    case 'task':
      return taskPath({ id: item.id, number: item.number, projectKey: item.project_key })
    case 'task_comment':
      return `${taskPath({ id: item.task_id, number: item.number, projectKey: item.project_key })}?comment=${encodeURIComponent(item.comment_id)}`
    case 'project':
      return `/tasks?project=${encodeURIComponent(item.id)}`
    case 'pull': {
      const [owner, repo] = item.repository.split('/')
      return owner && repo ? `${here.pathname}${withPull(here.search, { owner, repo, number: item.number })}` : item.url
    }
    case 'page':
      return `/docs/${item.id}`
    case 'page_comment':
      return `/docs/${item.page_id}?thread=${encodeURIComponent(item.thread_id)}`
    case 'conversation':
      return conversationPath(item.id)
    case 'message':
      return messagePath({ id: item.message.id, conversationId: item.conversation_id, threadRootId: item.message.thread_root_id ?? null })
    case 'mail':
      return `/mail/t/${encodeURIComponent(item.id)}`
    case 'person':
      return null
  }
}

/** The plain title of a result (for the preview's heading and screen readers). */
export function itemTitle(item: SearchItem): string {
  switch (item.kind) {
    case 'task': return item.title
    case 'task_comment': return item.task_title
    case 'project': return item.name
    case 'pull': return item.title
    case 'page': return item.title || 'Untitled'
    case 'page_comment': return item.page_title || 'Untitled'
    case 'conversation': return item.name ? `#${item.name}` : item.member_names.join(', ')
    case 'message': return item.message.body
    case 'mail': return item.subject || '(no subject)'
    case 'person': return item.display_name
  }
}

/** Whether the row has a second line (it is taller). */
export function rowHasDetail(item: SearchItem): boolean {
  switch (item.kind) {
    case 'task': return Boolean(item.snippet)
    case 'task_comment': case 'page_comment': return true
    case 'page': return Boolean(item.snippet)
    case 'conversation': return Boolean(item.topic)
    case 'mail': return true
    case 'person': return Boolean(item.title)
    default: return false
  }
}
