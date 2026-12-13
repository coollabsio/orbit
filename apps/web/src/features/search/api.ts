// ⌘K's search over everything (`GET /search`): one request per pause in typing, the last answer kept while the next
// loads, and a request that a newer one replaced cancelled.
import { useEffect } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { apiClient } from '@/api/client'
import { useDebouncedValue } from '@/lib/useDebouncedValue'
import { listMatchingTaskIds, listRecentItems, listSearchResults, recordVisit } from '@orbit/api/generated/sdk.gen'
import type { SearchItem, SearchResults, VisitKind } from '@orbit/api/generated/types.gen'
import { searchText, type SearchScope } from '@orbit/api/searchScopes'

export const searchKey = (workspaceId: string, q: string, scope: SearchScope | null, target: string | null) =>
  ['workspace', workspaceId, 'search', scope ?? 'all', target ?? '', q] as const

/**
 * Results for `q` in one tab (`null`: All), narrowed to `target` (a channel's or project's token, already in `q`);
 * idle while `q` has no word. The last answer stays while typing, but not into another tab or target: its rows would
 * open items of the tab that was left.
 */
export function useUnifiedSearch(workspaceId: string, q: string, scope: SearchScope | null, target: string | null) {
  const query = searchText(q)
  // text without a letter or digit is not sent, and does not keep the results of an earlier query
  const searchable = /[\p{L}\p{N}]/u.test(query)
  return useQuery({
    queryKey: searchKey(workspaceId, query, scope, target),
    enabled: searchable,
    placeholderData: (previous: SearchResults | undefined, previousQuery) =>
      searchable && previousQuery?.queryKey[3] === (scope ?? 'all') && previousQuery.queryKey[4] === (target ?? '') ? previous : undefined,
    staleTime: 15_000,
    queryFn: async ({ signal }): Promise<SearchResults> => {
      const { data } = await listSearchResults({
        client: apiClient,
        path: { workspace_id: workspaceId },
        // the caller's clock, for the days of `before:`, `after:`, `due:` and "last week"
        query: { q: query, utc_offset: -new Date().getTimezoneOffset(), ...(scope ? { section: scope } : {}) },
        signal,
        throwOnError: true,
      })
      if (!data) throw new Error('Search response was empty.')
      return data
    },
  })
}

export interface MatchingTasks {
  ids: ReadonlySet<string>
  complete: boolean
}

/**
 * The task list's quick search: the ids of the tasks whose title, description or comments match `search` (every
 * word, word forms, any order), or that an identifier names. `complete` is false when more matched than the server
 * returns: a task left out may still match. `undefined` while the search is blank or loading, so the list filters
 * locally in the meantime.
 */
export function useMatchingTaskIds(workspaceId: string, search: string): MatchingTasks | undefined {
  const typed = searchText(search)
  const q = useDebouncedValue(typed, 200)
  const query = useQuery({
    queryKey: ['workspace', workspaceId, 'search', 'task-ids', q],
    enabled: /[\p{L}\p{N}]/u.test(q),
    staleTime: 15_000,
    queryFn: async ({ signal }) => {
      const { data } = await listMatchingTaskIds({ client: apiClient, path: { workspace_id: workspaceId }, query: { q }, signal, throwOnError: true })
      return { ids: new Set(data?.ids ?? []), complete: data?.complete ?? false }
    },
  })
  // answers for an older query do not filter the current one
  return q === typed ? query.data : undefined
}

export const recentItemsKey = (workspaceId: string) => ['workspace', workspaceId, 'search', 'recent'] as const

/** What the caller opened recently (tasks, docs, conversations, mail), newest first: ⌘K before typing. */
export function useRecentItems(workspaceId: string, enabled = true) {
  return useQuery({
    queryKey: recentItemsKey(workspaceId),
    enabled,
    staleTime: 30_000,
    queryFn: async ({ signal }): Promise<SearchItem[]> => {
      const { data } = await listRecentItems({ client: apiClient, path: { workspace_id: workspaceId }, query: { limit: 10 }, signal, throwOnError: true })
      return data?.items ?? []
    },
  })
}

/** An item stays open this long before it counts as visited (skimming through a list does not). */
const VISIT_AFTER_MS = 1500

/** The visits sent so far: each waits for the one before, so the server stamps them in the order they happened. */
let visits: Promise<unknown> = Promise.resolve()

/**
 * Records that a task, conversation or mail thread was opened, once it has stayed open for a moment (one per mount).
 * Failures are ignored: the recent list is a convenience.
 */
export function useItemVisit(workspaceId: string, kind: VisitKind, id: string | null | undefined) {
  const queryClient = useQueryClient()
  useEffect(() => {
    if (!id) return
    const timer = setTimeout(() => {
      visits = visits
        .then(() => recordVisit({ client: apiClient, path: { workspace_id: workspaceId }, body: { kind, id }, throwOnError: true }))
        .then(() => queryClient.invalidateQueries({ queryKey: recentItemsKey(workspaceId) }))
        .catch(() => {})
    }, VISIT_AFTER_MS)
    return () => clearTimeout(timer)
  }, [workspaceId, kind, id, queryClient])
}
