import type { NotificationRecord } from './orbit'
import { pullRoute } from './pull-route'

const IMPORT_NAMES: Record<string, string> = { asana: 'Asana', linear: 'Linear', trello: 'Trello', notion: 'Notion', obsidian: 'Obsidian' }

/** Where a notification leads in the app: its conversation, page, task, import or the chat reports, as on the web. */
export function notificationTarget(notification: NotificationRecord): string | null {
  if (notification.kind.startsWith('github_')) {
    const [owner, repo] = (notification.github_repository ?? '').split('/')
    return owner && repo && notification.github_pull_number ? pullRoute({ owner, repo, number: notification.github_pull_number }) : null
  }
  if (notification.kind === 'import_finished') {
    const source = notification.import_source ?? ''
    return IMPORT_NAMES[source] && notification.import_id ? `/settings/import/${source}/${notification.import_id}` : null
  }
  if (notification.kind === 'chat_mentioned' && notification.chat_conversation_id) return `/chat/${notification.chat_conversation_id}`
  if (notification.kind === 'chat_reported') return '/settings/reports'
  if (notification.kind === 'drive_shared') {
    // the file route sends a folder on to its drive, so an item whose kind is not known yet still opens
    if (notification.drive_item_id) return `/drive/${notification.drive_item_kind === 'folder' ? 'folder' : 'file'}/${notification.drive_item_id}`
    return notification.drive_id ? `/drive/${notification.drive_id}` : null
  }
  if (notification.page_id) return `/docs/${notification.page_id}`
  return notification.task_id ? `/tasks/${notification.task_id}` : null
}

/** The second line of a notice (the web's `notificationLine`): the Orbit actor and the body, except for imports (the
 *  user's own) and GitHub notices (their title names the GitHub account, which may have no Orbit account). */
export function notificationLine(notification: NotificationRecord, body: string, actorName: string | undefined): string {
  if (!actorName || notification.import_id || notification.kind.startsWith('github_')) return body
  return `${actorName} · ${body}`
}

/** The current status of a task notification's task (the web's `notificationTaskStatus`); `done` when the task is
 *  completed, cancelled or a duplicate. */
export function notificationTaskStatus(notification: NotificationRecord) {
  const { task_status_name: name, task_status_color: color, task_status_category: category } = notification
  if (!name || !color || !category) return undefined
  return { name, color, category, done: category === 'completed' || category === 'cancelled' || category === 'duplicate' }
}

/** The Activity "Mentions" tab. */
export const isMention = (notification: NotificationRecord) =>
  ['comment_mentioned', 'description_mentioned', 'page_comment_mentioned', 'page_mentioned', 'chat_mentioned'].includes(notification.kind)

/** The web inbox's wording (`notificationCopy` in `features/inbox/api.ts`). */
export function notificationCopy(notification: NotificationRecord, pageTitle: string | undefined, actorName: string | undefined): { title: string; body: string } {
  const actor = actorName ?? 'Someone'
  const page = pageTitle === undefined ? 'a page' : `“${pageTitle.trim() || 'Untitled'}”`
  if (notification.kind.startsWith('github_')) {
    // the GitHub login: who acted may have no Orbit account
    const who = notification.github_actor_login ?? 'Someone'
    const body = `${notification.github_repository ?? ''}#${notification.github_pull_number ?? ''}`
    if (notification.kind === 'github_review_requested') return { title: `${who} asked for your review`, body }
    if (notification.kind === 'github_merged') return { title: `${who} merged your pull request`, body }
    if (notification.github_review_state === 'approved') return { title: `${who} approved your pull request`, body }
    if (notification.github_review_state === 'changes_requested') return { title: `${who} requested changes`, body }
    return { title: `${who} commented on your pull request`, body }
  }
  switch (notification.kind) {
    case 'drive_shared': {
      if (notification.drive_item_id) {
        const name = notification.drive_item_name
        return { title: `${actor} shared ${name ? `“${name}”` : 'an item'} with you`, body: 'Open it in Drive.' }
      }
      return { title: `${actor} added you to a shared drive`, body: notification.drive_name ?? 'Open the drive.' }
    }
    case 'import_finished': {
      const name = IMPORT_NAMES[notification.import_source ?? ''] ?? 'An'
      return notification.import_status === 'failed'
        ? { title: `${name} import failed`, body: 'Open the import to see what happened.' }
        : { title: `${name} import complete`, body: 'Open the import to see what was imported.' }
    }
    case 'chat_mentioned':
      return { title: `${actor} mentioned you in chat`, body: 'Open the conversation to see the message.' }
    case 'chat_reported':
      return { title: `${actor} reported a chat message`, body: 'Open the reports to see the message.' }
    case 'page_mentioned':
      return { title: `${actor} mentioned you in ${page}`, body: 'Open the page to see where.' }
    case 'page_comment_mentioned':
      return { title: 'You were mentioned in a comment', body: `Someone mentioned you in a comment on ${page}.` }
    case 'comment_mentioned':
      return { title: 'You were mentioned', body: 'Someone mentioned you in a task comment.' }
    case 'description_mentioned':
      return { title: 'You were mentioned', body: 'Someone mentioned you in a task description.' }
    default:
      return { title: 'You were assigned a task', body: 'A task was assigned to you.' }
  }
}
