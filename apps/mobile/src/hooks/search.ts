import { listMatchingTaskIds } from '@orbit/api/generated/sdk.gen'
import type { VisitKind } from '@orbit/api/generated/types.gen'
import { searchText, type SearchScope } from '@orbit/api/searchScopes'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useEffect, useState } from 'react'

import { keys } from '../data/keys'
import { recentItems, recordItemVisit, searchEverything } from '../data/search-api'
import { useOrbit } from '../orbit-context'

/**
 * Results for `query` in one tab (`null`: All), narrowed to `target` (a channel's or project's token, already in
 * `query`), once typing pauses. The last results stay while the next load, but not into another tab or target: their
 * rows would open items of the tab that was left. `sent` is the text the results answer (their suggestion ranges
 * point into it).
 */
export function useSearchEverything(query: string, scope: SearchScope | null, target: string | null) {
  const { client, workspaceId } = useOrbit()
  const typed = searchText(query)
  const [q, setQ] = useState(typed)
  useEffect(() => {
    const timer = setTimeout(() => setQ(typed), 200)
    return () => clearTimeout(timer)
  }, [typed])
  // text without a letter or digit is not sent: no loading, and no results of an earlier query
  const searchable = /[\p{L}\p{N}]/u.test(q)
  const search = useQuery({
    queryKey: ['workspace', workspaceId, 'search', scope ?? 'all', target ?? '', q],
    queryFn: ({ signal }) => searchEverything(client, workspaceId, q, scope, signal),
    enabled: searchable,
    placeholderData: (previous, previousQuery) =>
      searchable && previousQuery?.queryKey[3] === (scope ?? 'all') && previousQuery.queryKey[4] === (target ?? '') ? previous : undefined,
    staleTime: 15_000,
  })
  return { search, sent: q, searchable }
}

/**
 * A task list's quick search: the ids of the tasks whose title, description or comments match `search` (every word,
 * word forms, any order), or that an identifier names; `complete` is false when more matched than the server returns.
 * `undefined` while blank or loading: the list filters locally.
 */
export function useMatchingTaskIds(search: string): { ids: ReadonlySet<string>; complete: boolean } | undefined {
  const { client, workspaceId } = useOrbit()
  const typed = searchText(search)
  const [q, setQ] = useState(typed)
  useEffect(() => {
    const timer = setTimeout(() => setQ(typed), 200)
    return () => clearTimeout(timer)
  }, [typed])
  const query = useQuery({
    queryKey: [...keys.taskSearchIds(workspaceId), q],
    queryFn: async ({ signal }) => {
      const { data } = await listMatchingTaskIds({ client, path: { workspace_id: workspaceId }, query: { q }, signal, throwOnError: true })
      return { ids: new Set(data.ids), complete: data.complete }
    },
    enabled: /[\p{L}\p{N}]/u.test(q),
    staleTime: 15_000,
  })
  // answers for an older query do not filter the current one
  return q === typed ? query.data : undefined
}

const recentKey = (workspaceId: string) => ['workspace', workspaceId, 'search', 'recent'] as const

/** What the caller opened last, of every kind, newest first: the search screen before typing. */
export function useRecentItems() {
  const { client, workspaceId } = useOrbit()
  return useQuery({
    queryKey: recentKey(workspaceId),
    queryFn: ({ signal }) => recentItems(client, workspaceId, signal),
    staleTime: 30_000,
  })
}

/** The visits sent so far: each waits for the one before, so the server stamps them in the order they happened. */
let visits: Promise<unknown> = Promise.resolve()

/**
 * Records that a task, conversation or mail thread was opened, once it has stayed open for a moment (one per mount).
 * Failures are ignored: the recent list is a convenience.
 */
export function useItemVisit(kind: VisitKind, id: string | null | undefined) {
  const { client, workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  useEffect(() => {
    if (!id) return
    const timer = setTimeout(() => {
      visits = visits
        .then(() => recordItemVisit(client, workspaceId, kind, id))
        .then(() => queryClient.invalidateQueries({ queryKey: recentKey(workspaceId) }))
        .catch(() => {})
    }, 1500)
    return () => clearTimeout(timer)
  }, [client, workspaceId, kind, id, queryClient])
}
