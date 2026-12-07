/** The search over everything (`GET /search`), as the web's ⌘K asks it. No React. */
import { listRecentItems, listSearchResults, recordVisit } from '@orbit/api/generated/sdk.gen'
import type { SearchItem, SearchResults, VisitKind } from '@orbit/api/generated/types.gen'
import type { SearchScope } from '@orbit/api/searchScopes'

import type { OrbitClient } from './orbit'

export async function searchEverything(client: OrbitClient, workspaceId: string, q: string, scope: SearchScope | null, signal?: AbortSignal): Promise<SearchResults> {
  return (await listSearchResults({ client, path: { workspace_id: workspaceId }, query: { q, utc_offset: -new Date().getTimezoneOffset(), ...(scope ? { section: scope } : {}) }, signal, throwOnError: true })).data
}

/** What the caller opened last (tasks, docs, conversations, mail), newest first. */
export async function recentItems(client: OrbitClient, workspaceId: string, signal?: AbortSignal): Promise<SearchItem[]> {
  return (await listRecentItems({ client, path: { workspace_id: workspaceId }, query: { limit: 10 }, signal, throwOnError: true })).data.items
}

/** Records that a task, conversation or mail thread was opened, for the recent items. */
export async function recordItemVisit(client: OrbitClient, workspaceId: string, kind: VisitKind, id: string): Promise<void> {
  await recordVisit({ client, path: { workspace_id: workspaceId }, body: { kind, id }, throwOnError: true })
}
