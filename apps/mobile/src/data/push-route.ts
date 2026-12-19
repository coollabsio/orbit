/**
 * Where a tapped push notification leads. The server sends the web app's path (`url` beside `aps` on iOS, in the FCM
 * `data` on Android); the app opens the screen that shows the same thing. No React.
 */

import { mailRoute } from './mail'
import { pullRoute } from './pull-route'

/** The `/profile/*` pages the app has, under Settings. */
const ACCOUNT_PAGES = new Set(['notifications', 'security', 'sessions', 'appearance', 'agentic', 'assistant'])

/**
 * The app route for a web path: `/chat/<id>?thread=<root>` → `/chat/thread/<root>`, `/views/<view>` →
 * `/tasks/view/<view>`, `/views/<view>/<task>` → `/tasks/<task>`, `/profile/notifications` → `/settings/notifications`, `/mail/…/t/<thread>` → `/mail/<thread>`. `null` for a path the app has no screen for.
 */
export function pushRoute(url: string): string | null {
  const match = /^(?:[a-z]+:\/\/[^/]+)?(\/[^?#]*)?(?:\?([^#]*))?/i.exec(url.trim())
  const path = match?.[1] ?? '/'
  // React Native's URLSearchParams cannot read: the one key the server sends is read by hand
  const threadParam = /(?:^|&)thread=([^&]+)/.exec(match?.[2] ?? '')?.[1]
  const parts = path.split('/').filter(Boolean).map(decodeURIComponent)
  const [section, first, second, third] = parts

  switch (section) {
    case undefined:
      return '/'
    case 'chat': {
      if (!first) return '/chat'
      if (first === 'unreads' || first === 'threads' || first === 'browse') return `/chat/${first}`
      const thread = second === 'thread' && third ? third : threadParam && decodeURIComponent(threadParam)
      return thread ? `/chat/thread/${thread}` : `/chat/${first}`
    }
    case 'tasks': {
      // `/tasks/pulls/<owner>/<repo>/<number>[?comment=<id>]`: a pull request (from a review notification), which the
      // app opens over the current tab
      if (first === 'pulls') {
        const fourth = parts[4]
        if (!second || !third || !fourth || !/^\d+$/.test(fourth)) return '/tasks'
        const comment = /(?:^|&)comment=(\d+)/.exec(match?.[2] ?? '')?.[1]
        return pullRoute({ owner: second, repo: third, number: Number(fourth) }, comment ? Number(comment) : undefined)
      }
      if (first === 'projects') return second && third === 'pulls' ? `/tasks/project/${encodeURIComponent(second)}/pulls` : '/tasks'
      return first ? `/tasks/${first}` : '/tasks'
    }
    case 'views':
      return second ? `/tasks/${second}` : first ? `/tasks/view/${first}` : '/tasks/views'
    case 'docs':
      return first && first !== 'import' ? (first === 'trash' ? '/docs/trash' : `/docs/${first}`) : '/docs'
    case 'mail':
      return mailRoute(parts.slice(1))
    case 'activity':
    case 'inbox': {
      // an automation notice: its run, in the assistant
      const assistant = /(?:^|&)assistant=([^&]+)/.exec(match?.[2] ?? '')?.[1]
      return assistant ? `/assistant?conversation=${assistant}` : '/activity'
    }
    case 'profile':
    case 'settings':
      // the account GitHub page; `/settings/github` is the workspace's GitHub App
      if (section === 'profile' && first === 'github') return '/settings/github-account'
      if (first && ACCOUNT_PAGES.has(first)) return `/settings/${first}`
      return section === 'profile' && (!first || first === 'general') ? '/settings/profile' : '/settings'
    default:
      return null
  }
}

/**
 * The web path a notification carries. On iOS the remote payload is in `trigger.payload` (expo-notifications puts only
 * an Expo-style `body` key in `content.data`). On Android expo-notifications puts the FCM `data` in `content.data`.
 */
type PushRequest = { content: { data?: Record<string, unknown> | null }; trigger?: unknown }

function pushField(request: PushRequest, key: string): string | null {
  const payload = (request.trigger as { payload?: Record<string, unknown> } | null | undefined)?.payload
  const value = payload?.[key] ?? request.content.data?.[key]
  return typeof value === 'string' && value.length > 0 ? value : null
}

export const pushUrl = (request: PushRequest) => pushField(request, 'url')

/** The user the notification is for, so a phone with several accounts opens the right one; older servers send none. */
export const pushUserId = (request: PushRequest) => pushField(request, 'user_id')
