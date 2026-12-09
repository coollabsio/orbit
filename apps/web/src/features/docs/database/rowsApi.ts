import { useCallback, useEffect, useMemo, useRef, useSyncExternalStore } from 'react'
import { keepPreviousData, useInfiniteQuery, useQuery, useQueryClient, type QueryClient, type QueryKey } from '@tanstack/react-query'
import { apiClient } from '@/api/client'
import { queryKeys } from '@/api/queryKeys'
import { queryDatabase } from '@orbit/api/generated/sdk.gen'
import type { DatabaseDetail, DatabaseRow, DatabaseRowDetail, DatabaseRowPage } from '@orbit/api/generated/types.gen'
import { ApiProblem } from '@orbit/api/problem'
import { refetchWhileIndexing, retryRows, viewProblem } from '@orbit/database/errors'
import { FIRST_PAGE, loadedRows, nextPageParam, previousPageParam, type PageParam, type RowModel, type RowPages, type RowsRequest } from '@orbit/database/pages'
import type { Property, Row } from '@orbit/database/types'
import { parseProperty, parseRow } from '@orbit/database/values'

/** Every query of a database's rows sits under the database's key: a write's or realtime's refetch of it reaches them. */
export function rowsPrefix(workspaceId: string, databaseId: string) {
  return [...queryKeys.database(workspaceId, databaseId), 'rows'] as const
}

export function rowsKey(workspaceId: string, databaseId: string, request: RowsRequest) {
  return [...rowsPrefix(workspaceId, databaseId), request] as const
}

/** The rows created on this device, one page under the rows key: the views pin them where they were added (spec 7.2). */
const CREATED: RowsRequest = { limit: 0 }
/** The key of a query that waits for its request. */
const IDLE: RowsRequest = { limit: -1 }

function createdKey(workspaceId: string, databaseId: string) {
  return rowsKey(workspaceId, databaseId, CREATED)
}

async function fetchPage(workspaceId: string, databaseId: string, request: RowsRequest, cursor: string | null, signal?: AbortSignal): Promise<DatabaseRowPage> {
  const { data } = await queryDatabase({
    client: apiClient,
    path: { workspace_id: workspaceId, database_id: databaseId },
    body: { ...request, ...(cursor ? { cursor } : {}) },
    signal,
    throwOnError: true,
  })
  if (!data) throw new Error('Query database response was empty.')
  return data
}

function isInvalidCursor(error: unknown): boolean {
  return error instanceof ApiProblem && error.code === 'invalid_cursor'
}

/** The `viewProblem` of a rows query of the database on screen: why the server refuses the view's query, or null. */
export function useViewProblem(workspaceId: string, databaseId: string): string | null {
  const cache = useQueryClient().getQueryCache()
  const subscribe = useCallback((onChange: () => void) => cache.subscribe(onChange), [cache])
  const problem = () =>
    cache
      .findAll({ queryKey: rowsPrefix(workspaceId, databaseId), type: 'active' })
      .map((query) => viewProblem(query.state.error))
      .find((detail) => detail !== null) ?? null
  return useSyncExternalStore(subscribe, problem)
}

export type RowPagesOptions = {
  /** A scrolled list keeps this many pages; a list that only grows ("Load more", a board column) keeps them all. */
  maxPages?: number
  /** Keeps the last pages on screen while another query (a calendar month) loads. */
  keepPrevious?: boolean
}

/**
 * The pages of one query of `POST …/query` and their rows parsed for the view. `null` waits. A `400 invalid_cursor`
 * (the query's schema changed between two pages) starts the list again from the top, once per query: when a cursor
 * fails again, the list keeps the rows it has and `loadPage` asks for no more, rather than starting over forever.
 */
export function useRowPages(workspaceId: string, databaseId: string, request: RowsRequest | null, properties: readonly Property[], options: RowPagesOptions = {}) {
  const queryClient = useQueryClient()
  const key = rowsKey(workspaceId, databaseId, request ?? IDLE)
  const query = useInfiniteQuery({
    queryKey: key,
    enabled: request !== null,
    initialPageParam: FIRST_PAGE,
    queryFn: ({ pageParam, signal }) => fetchPage(workspaceId, databaseId, request!, (pageParam as PageParam).cursor, signal),
    getNextPageParam: nextPageParam,
    getPreviousPageParam: previousPageParam,
    ...(options.maxPages ? { maxPages: options.maxPages } : {}),
    ...(options.keepPrevious ? { placeholderData: keepPreviousData } : {}),
    retry: retryRows,
    refetchInterval: refetchWhileIndexing,
  })
  const failed = isInvalidCursor(query.error)
  const keyText = JSON.stringify(key)
  const restarted = useRef(new Set<string>())
  useEffect(() => {
    if (!failed || restarted.current.has(keyText)) return
    restarted.current.add(keyText)
    void queryClient.resetQueries({ queryKey: JSON.parse(keyText) as QueryKey, exact: true })
  }, [failed, queryClient, keyText])
  const data = query.data as RowPages | undefined
  const rows = useMemo(() => loadedRows(data).map((row) => parseRow(row, properties)), [data, properties])
  return { query, data, rows }
}

/** Loads the next or previous page unless one is on its way or the server refused a cursor of the query. */
export function loadPage(query: ReturnType<typeof useRowPages>['query'], which: 'next' | 'previous' | null): void {
  if (!which || query.isFetching || isInvalidCursor(query.error)) return
  if (which === 'next') void query.fetchNextPage()
  else void query.fetchPreviousPage()
}

/** The rows created on this device, parsed (see `CREATED`). */
export function useCreatedRows(workspaceId: string, databaseId: string, properties: readonly Property[]): Row[] {
  const queryClient = useQueryClient()
  const key = createdKey(workspaceId, databaseId)
  const { data } = useQuery({
    queryKey: key,
    // Nothing to fetch: a refetch (realtime) keeps what this device added.
    queryFn: () => queryClient.getQueryData<RowPages>(key) ?? emptyPages(),
    staleTime: Infinity,
  })
  return useMemo(() => loadedRows(data).map((row) => parseRow(row, properties)), [data, properties])
}

function emptyPages(): RowPages {
  return { pages: [{ rows: [], next_cursor: null, total: 0, related_pages: {} }], pageParams: [FIRST_PAGE] }
}

/** Remembers a row created on this device, so the view that made it pins it. */
export function rememberCreatedRow(queryClient: QueryClient, workspaceId: string, databaseId: string, row: DatabaseRow): void {
  queryClient.setQueryData<RowPages>(createdKey(workspaceId, databaseId), (data) => {
    const base = data ?? emptyPages()
    const [first, ...rest] = base.pages
    return { ...base, pages: [{ ...first!, rows: [...first!.rows.filter((other) => other.id !== row.id), row] }, ...rest] }
  })
}

/** Every cached query of the database's rows, with its request. */
export function rowQueries(queryClient: QueryClient, workspaceId: string, databaseId: string): [QueryKey, RowPages, RowsRequest][] {
  return queryClient
    .getQueriesData<RowPages>({ queryKey: rowsPrefix(workspaceId, databaseId) })
    .flatMap(([key, data]) => (data?.pages ? [[key, data, key[key.length - 1] as RowsRequest] as [QueryKey, RowPages, RowsRequest]] : []))
}

/** Changes every cached query of the database's rows. */
export function changeRows(queryClient: QueryClient, workspaceId: string, databaseId: string, change: (data: RowPages, request: RowsRequest) => RowPages): void {
  for (const [key, data, request] of rowQueries(queryClient, workspaceId, databaseId)) {
    const next = change(data, request)
    if (next !== data) queryClient.setQueryData(key, next)
  }
}

/** The key of one row's query (`GET …/rows/{row}`: a row page or peek). Under the database's key, so writes and realtime refetch it. */
export function rowKey(workspaceId: string, databaseId: string, rowId: string) {
  return [...queryKeys.database(workspaceId, databaseId), 'row', rowId] as const
}

/** Changes the cached query of one row, when a row page or peek has it. */
export function changeCachedRow(queryClient: QueryClient, workspaceId: string, databaseId: string, rowId: string, change: (row: DatabaseRow) => DatabaseRow): void {
  queryClient.setQueryData<DatabaseRowDetail>(rowKey(workspaceId, databaseId, rowId), (data) => data && { ...data, row: change(data.row) })
}

/** Every row the cache holds for the database, once each (a moved row's neighbors). */
export function cachedRows(queryClient: QueryClient, workspaceId: string, databaseId: string): DatabaseRow[] {
  const byId = new Map<string, DatabaseRow>()
  for (const [, data] of rowQueries(queryClient, workspaceId, databaseId)) for (const row of loadedRows(data)) byId.set(row.id, row)
  return [...byId.values()]
}

/** The properties and a viewer for placing a changed row in the cached pages (the next fetch corrects names and dates). */
export function rowModel(detail: DatabaseDetail | undefined, timeZone: string): RowModel {
  return {
    properties: (detail?.properties ?? []).map(parseProperty).sort((a, b) => a.position - b.position),
    ctx: { userId: '', now: Date.now(), timeZone, members: new Map() },
  }
}

/**
 * The first page of a one-row query: the footer's calculations of a table, the column and lane counts of a board, over
 * every row that matches. The last answer stays while a new one loads.
 */
export function useFirstPage(workspaceId: string, databaseId: string, request: RowsRequest | null) {
  return useQuery({
    queryKey: [...rowsPrefix(workspaceId, databaseId), 'first', request],
    enabled: request !== null,
    queryFn: ({ signal }) => fetchPage(workspaceId, databaseId, request!, null, signal),
    placeholderData: keepPreviousData,
    retry: retryRows,
    refetchInterval: refetchWhileIndexing,
  })
}

/** Every row of a query, page after page (the CSV export). */
export async function fetchAllRows(workspaceId: string, databaseId: string, request: RowsRequest): Promise<DatabaseRow[]> {
  const rows: DatabaseRow[] = []
  let cursor: string | null = null
  do {
    const page: DatabaseRowPage = await fetchPage(workspaceId, databaseId, { ...request, limit: 200 }, cursor)
    rows.push(...page.rows)
    cursor = page.next_cursor
  } while (cursor)
  return rows
}
