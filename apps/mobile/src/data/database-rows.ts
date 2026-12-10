/**
 * The pages of a database's rows (`POST …/query`), as on the web (`features/docs/database/rowsApi.ts`): the query
 * options, the cache of every loaded query and the changes a write makes to it. No React, so tests drive it with a
 * `QueryClient`.
 */
import { queryDatabase } from '@orbit/api/generated/sdk.gen'
import type { DatabaseDetail, DatabaseRelatedPage, DatabaseRow, DatabaseRowDetail, DatabaseRowPage, DatabaseViewConfig } from '@orbit/api/generated/types.gen'
import { ApiProblem } from '@orbit/api/problem'
import { refetchWhileIndexing, retryRows } from '@orbit/database/errors'
import { FIRST_PAGE, loadedRows, nextPageParam, patchRow, placeRow, previousPageParam, queryConfig, relatedPagesOf, type PageParam, type RowModel, type RowPages, type RowsRequest } from '@orbit/database/pages'
import type { DatabaseView, Property, ViewConfig, ViewContext } from '@orbit/database/types'
import { parseProperty } from '@orbit/database/values'
import { infiniteQueryOptions, type QueryClient, type QueryKey } from '@tanstack/react-query'

import { keys } from './keys'
import type { OrbitClient } from './orbit'

/** Every query of a database's rows sits under the database's key: a write's or realtime's refetch of it reaches them. */
export const rowsPrefix = (workspaceId: string, databaseId: string) => [...keys.database(workspaceId, databaseId), 'rows'] as const

export const rowsKey = (workspaceId: string, databaseId: string, request: RowsRequest) => [...rowsPrefix(workspaceId, databaseId), request] as const

/** The rows created on this device, one page under the rows key: the views pin them where they were added. */
const CREATED: RowsRequest = { limit: 0 }
/** The key of a query that waits for its request. */
const IDLE: RowsRequest = { limit: -1 }

export const createdKey = (workspaceId: string, databaseId: string) => rowsKey(workspaceId, databaseId, CREATED)

/** The key of one row's query (`GET …/rows/{row}`: a row page), under the database's key so refetches reach it. */
export const rowKey = (workspaceId: string, databaseId: string, rowId: string) => [...keys.database(workspaceId, databaseId), 'row', rowId] as const

/** Changes the cached query of one row, when a row page has it. */
export function changeCachedRow(queryClient: QueryClient, workspaceId: string, databaseId: string, rowId: string, change: (row: DatabaseRow) => DatabaseRow): void {
  queryClient.setQueryData<DatabaseRowDetail>(rowKey(workspaceId, databaseId, rowId), (data) => data && { ...data, row: change(data.row) })
}

/** The key of a one-row query read only for its first page's extras (`calculations`, `groups`, `bounds`). */
export const firstPageKey = (workspaceId: string, databaseId: string, request: RowsRequest | null) => [...rowsPrefix(workspaceId, databaseId), 'first', request] as const

export async function fetchPage(client: OrbitClient, workspaceId: string, databaseId: string, request: RowsRequest, cursor: string | null, signal?: AbortSignal): Promise<DatabaseRowPage> {
  const { data } = await queryDatabase({
    client,
    path: { workspace_id: workspaceId, database_id: databaseId },
    body: { ...request, ...(cursor ? { cursor } : {}) },
    signal,
    throwOnError: true,
  })
  return data
}

/** The server refused a cursor (the query's schema changed between two pages): the list starts again from the top. */
export function isInvalidCursor(error: unknown): boolean {
  return error instanceof ApiProblem && error.code === 'invalid_cursor'
}

/**
 * Starts the pages of `key` again from the top after a `400 invalid_cursor`, once per key in `restarted`: when a cursor
 * fails again, the list keeps the rows it has rather than starting over forever. True when it started over.
 */
export function restartRefusedPages(queryClient: QueryClient, key: QueryKey, error: unknown, restarted: Set<string>): boolean {
  const keyText = JSON.stringify(key)
  if (!isInvalidCursor(error) || restarted.has(keyText)) return false
  restarted.add(keyText)
  void queryClient.resetQueries({ queryKey: key, exact: true })
  return true
}

/** The pages of one query; `null` waits. A list that only grows (`onEndReached`, "Show more") keeps every page. */
export function rowPagesOptions(client: OrbitClient, workspaceId: string, databaseId: string, request: RowsRequest | null) {
  return infiniteQueryOptions({
    queryKey: rowsKey(workspaceId, databaseId, request ?? IDLE),
    enabled: request !== null,
    initialPageParam: FIRST_PAGE,
    queryFn: ({ pageParam, signal }) => fetchPage(client, workspaceId, databaseId, request!, (pageParam as PageParam).cursor, signal),
    getNextPageParam: nextPageParam,
    getPreviousPageParam: previousPageParam,
    retry: retryRows,
    refetchInterval: refetchWhileIndexing,
  })
}

/** What a view asks for, without `limit`: its filter, sorts and search (debounced), in the viewer's zone. */
export type ViewRequest = Omit<RowsRequest, 'limit'>

export function viewRequest(view: Pick<DatabaseView, 'id'>, config: ViewConfig, options: { linkId: string; search: string; timeZone: string; groups?: boolean; calculations?: boolean }): ViewRequest {
  const search = options.search.trim()
  return {
    view_id: view.id,
    ...(options.linkId ? { link_id: options.linkId } : {}),
    config: queryConfig(config, { search, groups: options.groups, calculations: options.calculations }),
    ...(search ? { search } : {}),
    tz: options.timeZone,
  }
}

/**
 * A query sorted by the start date first, then by the view's own sorts: the phone timeline lists its rows by the month
 * their bar starts in, and rows with no start sort last. Without a start property the view's order stays.
 */
export function byStartDate(request: ViewRequest, startId: string | null): ViewRequest {
  if (!startId) return request
  const sorts = (request.config?.sorts ?? []).filter((sort) => sort.property_id !== startId)
  return { ...request, config: { ...request.config, sorts: [{ property_id: startId, direction: 'asc' }, ...sorts] } }
}

/** A relation picker's query of the target database: no view, only the title is searched. */
export function titleSearchRequest(properties: readonly Pick<Property, 'id' | 'type'>[], search: string, timeZone: string, limit: number): RowsRequest {
  const term = search.trim()
  const config: DatabaseViewConfig = {
    columns: [...properties].sort((a, b) => a.id.localeCompare(b.id)).map((property) => ({ property_id: property.id, width: 200, hidden: property.type !== 'title' })),
  }
  return { config, ...(term ? { search: term } : {}), tz: timeZone, limit }
}

/** A context that also knows the pages the loaded rows' relation values link to. */
export function withPageRelations(ctx: ViewContext, data: RowPages | undefined): ViewContext {
  return data ? { ...ctx, relatedPages: { ...ctx.relatedPages, ...relatedPagesOf(data) } } : ctx
}

function emptyPages(): RowPages {
  return { pages: [{ rows: [], next_cursor: null, total: 0, related_pages: {} }], pageParams: [FIRST_PAGE] }
}

/** The created rows' query: nothing to fetch, a refetch (realtime) keeps what this device added. */
export function createdOptions(queryClient: QueryClient, workspaceId: string, databaseId: string) {
  const key = createdKey(workspaceId, databaseId)
  return { queryKey: key, queryFn: () => queryClient.getQueryData<RowPages>(key) ?? emptyPages(), staleTime: Infinity }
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

/** Every row the cache holds for the database, once each. */
export function cachedRows(queryClient: QueryClient, workspaceId: string, databaseId: string): DatabaseRow[] {
  const byId = new Map<string, DatabaseRow>()
  for (const [, data] of rowQueries(queryClient, workspaceId, databaseId)) for (const row of loadedRows(data)) byId.set(row.id, row)
  return [...byId.values()]
}

/** What a change to the cached rows reads besides its query: every cached row and the database's properties. */
export type RowsContext = RowModel & { cached: DatabaseRow[] }

/** The properties and a viewer for placing a changed row in the cached pages (the next fetch corrects names and dates). */
export function rowsContext(queryClient: QueryClient, workspaceId: string, databaseId: string, timeZone: string): RowsContext {
  const detail = queryClient.getQueryData<DatabaseDetail>(keys.database(workspaceId, databaseId))
  return {
    properties: (detail?.properties ?? []).map(parseProperty).sort((a, b) => a.position - b.position),
    ctx: { userId: '', now: Date.now(), timeZone, members: new Map() },
    cached: cachedRows(queryClient, workspaceId, databaseId),
  }
}

/** A changed row put where each loaded query shows it (a board column it joined or left). */
export function placeChangedRow(data: RowPages, request: RowsRequest, rowId: string, change: (row: DatabaseRow) => DatabaseRow, context: RowsContext): RowPages {
  const row = context.cached.find((candidate) => candidate.id === rowId)
  return row ? placeRow(data, request, change(row), context) : data
}

/**
 * A row page saved elsewhere (its title or icon) in the cache: the row's own query and every loaded page of the
 * database's rows. Rows not loaded stay as they are.
 */
export function patchCachedRow(queryClient: QueryClient, workspaceId: string, databaseId: string, rowId: string, patch: Partial<DatabaseRow>): void {
  changeCachedRow(queryClient, workspaceId, databaseId, rowId, (row) => ({ ...row, ...patch }))
  changeRows(queryClient, workspaceId, databaseId, (data) => patchRow(data, rowId, (row) => ({ ...row, ...patch })))
}

/** Pages a relation cell now links to, in the first page of a query that holds the row (a write's answer has none). */
export function withRelatedPages(data: RowPages, rowId: string, pages: Readonly<Record<string, DatabaseRelatedPage>>): RowPages {
  if (!loadedRows(data).some((row) => row.id === rowId)) return data
  return { ...data, pages: data.pages.map((page, index) => (index === 0 ? { ...page, related_pages: { ...page.related_pages, ...pages } } : page)) }
}

/** Every row of a query, page after page (the CSV export). */
export async function fetchAllRows(client: OrbitClient, workspaceId: string, databaseId: string, request: ViewRequest): Promise<DatabaseRow[]> {
  const rows: DatabaseRow[] = []
  let cursor: string | null = null
  do {
    const page: DatabaseRowPage = await fetchPage(client, workspaceId, databaseId, { ...request, limit: 200 }, cursor)
    rows.push(...page.rows)
    cursor = page.next_cursor
  } while (cursor)
  return rows
}
