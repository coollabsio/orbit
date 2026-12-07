import { listMatchingTaskIds } from '@orbit/api/generated/sdk.gen'
import type { VisitKind } from '@orbit/api/generated/types.gen'
import type { SearchScope } from '@orbit/api/searchScopes'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useEffect, useState } from 'react'

import { recentItems, recordItemVisit, searchEverything } from '../data/search-api'
import { useOrbit } from '../orbit-context'

/**
 * Results for `query` in one tab (`null`: All), once typing pauses; the last results stay while the next load.
 * `sent` is the text the results answer (their suggestion ranges point into it).
 */
export function useSearchEverything(query: string, scope: SearchScope | null) {
  const { client, workspaceId } = useOrbit()
  const typed = query.trim().slice(0, 200)
  const [q, setQ] = useState(typed)
  useEffect(() => {
    const timer = setTimeout(() => setQ(typed), 200)
    return () => clearTimeout(timer)
  }, [typed])
  const search = useQuery({
    queryKey: ['workspace', workspaceId, 'search', scope ?? 'all', q],
    queryFn: ({ signal }) => searchEverything(client, workspaceId, q, scope, signal),
    enabled: /[\p{L}\p{N}]/u.test(q),
    placeholderData: (previous) => previous,
    staleTime: 15_000,
  })
  return { search, sent: q }
}

/**
 * A task list's quick search: the ids of the tasks whose title, description or comments match `search` (every word,
 * word forms, any order), or that an identifier names. `undefined` while blank or loading: the list filters locally.
 */
export function useMatchingTaskIds(search: string): ReadonlySet<string> | undefined {
  const { client, workspaceId } = useOrbit()
  const typed = search.trim().slice(0, 200)
  const [q, setQ] = useState(typed)
  useEffect(() => {
    const timer = setTimeout(() => setQ(typed), 200)
    return () => clearTimeout(timer)
  }, [typed])
  const query = useQuery({
    queryKey: ['workspace', workspaceId, 'search', 'task-ids', q],
    queryFn: async ({ signal }) => new Set((await listMatchingTaskIds({ client, path: { workspace_id: workspaceId }, query: { q }, signal, throwOnError: true })).data.ids),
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
      recordItemVisit(client, workspaceId, kind, id)
        .then(() => queryClient.invalidateQueries({ queryKey: recentKey(workspaceId) }))
        .catch(() => {})
    }, 1500)
    return () => clearTimeout(timer)
  }, [client, workspaceId, kind, id, queryClient])
}
