/**
 * The database queries and writes, as on the web (`features/docs/database/api.ts`, `rowsApi.ts`): the detail, the
 * pages of rows of each view, and writes that patch both at once and roll back on error.
 */
import { ApiProblem, isPaymentRequired } from '@orbit/api/problem'
import type { CreateDatabaseRowBody, DatabaseDetail, DatabaseRelatedPage, DatabaseRow, DatabaseRowDetail } from '@orbit/api/generated/types.gen'
import { databaseErrorMessage, refetchWhileIndexing, retryRows, viewProblem } from '@orbit/database/errors'
import { loadedRows, type RowPages, type RowsRequest } from '@orbit/database/pages'
import type { Property, Row, SelectOption, ViewConfig, ViewContext } from '@orbit/database/types'
import { parseDatabase, parseRow, patchValues } from '@orbit/database/values'
import { keepPreviousData, queryOptions, useInfiniteQuery, useMutation, useQuery, useQueryClient, type QueryKey } from '@tanstack/react-query'
import { useCallback, useEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react'

import { billingKey, workspaceBilling } from '../data/billing'
import * as api from '../data/database-api'
import {
  changeCachedRow,
  changeRows,
  createdOptions,
  fetchPage,
  firstPageKey,
  isInvalidCursor,
  placeChangedRow,
  rememberCreatedRow,
  restartRefusedPages,
  rowPagesOptions,
  rowKey,
  rowQueries,
  rowsContext,
  rowsPrefix,
  withRelatedPages,
  type RowsContext,
} from '../data/database-rows'
import { page } from '../data/orbit'
import { keys } from '../data/keys'
import { useOrbit } from '../orbit-context'
import { useMembers } from '../queries'

/** How long a view change waits before it saves for everyone (spec D1). */
const SAVE_DELAY_MS = 500

/** Shows a failed write's message (the screen's notice line). */
export type Notify = (message: string) => void

/** `linkId` empty: the database's own views; else a linked view block's views (spec 3.4). */
export function useDatabase(databaseId: string, linkId = '') {
  const { client, workspaceId } = useOrbit()
  return useQuery(databaseQuery(client, workspaceId, databaseId, linkId))
}

/** Whether `pageId` is a row template of its database `databaseId` (`null`: not a row). */
export function useIsTemplate(databaseId: string | null, pageId: string): boolean {
  const { client, workspaceId } = useOrbit()
  const { data } = useQuery({ ...databaseQuery(client, workspaceId, databaseId ?? '', ''), enabled: databaseId !== null })
  return data?.templates?.some((template) => template.id === pageId) ?? false
}

function databaseQuery(client: ReturnType<typeof useOrbit>['client'], workspaceId: string, databaseId: string, linkId: string) {
  return queryOptions({ queryKey: keys.database(workspaceId, databaseId, linkId), queryFn: () => api.database(client, workspaceId, databaseId, linkId), select: parseDatabase })
}

/** One live row with its computed values and the pages its relations link to (a row page). A trashed row is not found (no retry). */
export function useDatabaseRow(databaseId: string, rowId: string) {
  const { client, workspaceId } = useOrbit()
  return useQuery({
    queryKey: rowKey(workspaceId, databaseId, rowId),
    queryFn: () => api.row(client, workspaceId, databaseId, rowId),
    retry: (count, error) => !(error instanceof ApiProblem && error.status === 404) && count < 2,
  })
}

/** The viewer, the members and the clock that `@orbit/database` formats and filters with. */
export function useViewContext(): ViewContext {
  const { user } = useOrbit()
  const members = useMembers()
  const [now] = useState(() => Date.now())
  const [timeZone] = useState(() => Intl.DateTimeFormat().resolvedOptions().timeZone)
  return useMemo(
    () => ({ userId: user.id, now, timeZone, members: new Map((members.data ?? []).map((member) => [member.user_id, member.display_name])) }),
    [members.data, now, timeZone, user.id],
  )
}

/**
 * Adds pages a relation cell of `rowId` now links to (as the picker knows them) to every cached query holding the row
 * (its own query and the loaded pages): a write's response has no `related_pages`, the next read brings them.
 */
export function useRememberRelatedPages() {
  const { workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  return (rowId: string, pages: Readonly<Record<string, DatabaseRelatedPage>>) =>
    queryClient.setQueriesData<DatabaseDetail | DatabaseRowDetail | RowPages>({ queryKey: ['database', workspaceId] }, (data) => {
      if (data && 'pages' in data) return withRelatedPages(data, rowId, pages)
      return data && 'row' in data && data.row.id === rowId ? { ...data, related_pages: { ...data.related_pages, ...pages } } : data
    })
}

/**
 * The pages of one query of `POST …/query` and their rows parsed for the view; `null` waits. A `400 invalid_cursor`
 * starts the list again from the top, once per query (`restartRefusedPages`); then `loadNext` asks for no more.
 */
export function useRowPages(databaseId: string, request: RowsRequest | null, properties: readonly Property[], options: { keepPrevious?: boolean } = {}) {
  const { client, workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  const pagesOptions = rowPagesOptions(client, workspaceId, databaseId, request)
  const query = useInfiniteQuery({ ...pagesOptions, ...(options.keepPrevious ? { placeholderData: keepPreviousData } : {}) })
  const keyText = JSON.stringify(pagesOptions.queryKey)
  const restarted = useRef(new Set<string>())
  useEffect(() => {
    restartRefusedPages(queryClient, JSON.parse(keyText) as QueryKey, query.error, restarted.current)
  }, [query.error, queryClient, keyText])
  const data = query.data as RowPages | undefined
  const rows = useMemo(() => loadedRows(data).map((row) => parseRow(row, properties)), [data, properties])
  return { query, data, rows }
}

/** Loads the next page unless one is on its way, none is left or the server refused a cursor (`onEndReached`, "Show more"). */
export function loadNext(query: ReturnType<typeof useRowPages>['query']): void {
  if (query.hasNextPage && !query.isFetching && !isInvalidCursor(query.error)) void query.fetchNextPage()
}

/** The rows created on this device, parsed: the view that made one pins it where it was added. */
export function useCreatedRows(databaseId: string, properties: readonly Property[]): Row[] {
  const { workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  const { data } = useQuery(createdOptions(queryClient, workspaceId, databaseId))
  return useMemo(() => loadedRows(data).map((row) => parseRow(row, properties)), [data, properties])
}

/**
 * The first page of a one-row query: the footer's calculations, the board's column and lane counts, over every row
 * that matches. The last answer stays while a new one loads.
 */
export function useFirstPage(databaseId: string, request: RowsRequest | null) {
  const { client, workspaceId } = useOrbit()
  return useQuery({
    queryKey: firstPageKey(workspaceId, databaseId, request),
    enabled: request !== null,
    queryFn: ({ signal }) => fetchPage(client, workspaceId, databaseId, request!, null, signal),
    placeholderData: keepPreviousData,
    retry: retryRows,
    refetchInterval: refetchWhileIndexing,
  })
}

/** The `viewProblem` of a rows query of the database on screen: why the server refuses the view's query, or null. */
export function useViewProblem(databaseId: string): string | null {
  const { workspaceId } = useOrbit()
  const cache = useQueryClient().getQueryCache()
  const subscribe = useCallback((onChange: () => void) => cache.subscribe(onChange), [cache])
  const problem = () =>
    cache
      .findAll({ queryKey: rowsPrefix(workspaceId, databaseId), type: 'active' })
      .map((query) => viewProblem(query.state.error))
      .find((detail) => detail !== null) ?? null
  return useSyncExternalStore(subscribe, problem)
}

/** A read-only workspace (Orbit Cloud billing) refuses every write; the billing line already says so. */
/** Whether a linked view's host page is locked: its lock freezes the linked views. `true` until known, and without a host. */
export function useHostLocked(hostId: string): boolean {
  const { client, workspaceId } = useOrbit()
  const host = useQuery({ queryKey: keys.page(workspaceId, hostId), queryFn: () => page(client, workspaceId, hostId), enabled: hostId !== '' })
  return host.data ? host.data.locked_at !== null : true
}

export function useWorkspaceReadOnly(): boolean {
  const { client, workspaceId } = useOrbit()
  const billing = useQuery({ queryKey: billingKey(workspaceId), queryFn: () => workspaceBilling(client, workspaceId), enabled: false })
  return billing.data?.access === 'read_only'
}

interface WriteSpec<Vars, Result> {
  request: (vars: Vars) => Promise<Result>
  optimistic?: (detail: DatabaseDetail, vars: Vars) => DatabaseDetail
  /** The change shown at once in every loaded page of the database's rows (each query with its request). */
  rows?: (data: RowPages, request: RowsRequest, vars: Vars, context: RowsContext) => RowPages
  /** The row the write changes, in its own query (`useDatabaseRow`): shown at once, then the server's answer. */
  row?: {
    id: (vars: Vars) => string
    optimistic?: (row: DatabaseRow, vars: Vars) => DatabaseRow
    reconcile?: (row: DatabaseRow, result: Result, vars: Vars) => DatabaseRow
  }
  reconcile?: (detail: DatabaseDetail, result: Result, vars: Vars) => DatabaseDetail
  /** Puts the server's answer into the loaded pages of rows. */
  reconcileRows?: (data: RowPages, request: RowsRequest, result: Result, vars: Vars, context: RowsContext) => RowPages
  /** Refetch after success (positions renumbered or values converted on the server); the loaded pages refetch too. */
  refetch?: boolean
  error: string
}

type Snapshot = { detail: DatabaseDetail | undefined; rows: [QueryKey, RowPages][]; row?: [QueryKey, DatabaseRowDetail | undefined] }

export function useDatabaseWrite<Vars, Result>(databaseId: string, linkId: string, notify: Notify, spec: WriteSpec<Vars, Result>) {
  const { workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  const key = keys.database(workspaceId, databaseId, linkId)
  // The detail, its linked views and every query of its rows.
  const prefix = keys.database(workspaceId, databaseId)
  const [timeZone] = useState(() => Intl.DateTimeFormat().resolvedOptions().timeZone)
  return useMutation<Result, Error, Vars, Snapshot>({
    mutationFn: spec.request,
    onMutate: async (vars) => {
      await queryClient.cancelQueries({ queryKey: prefix })
      const detail = queryClient.getQueryData<DatabaseDetail>(key)
      const rows = rowQueries(queryClient, workspaceId, databaseId).map(([rowsKey, data]) => [rowsKey, data] as [QueryKey, RowPages])
      if (detail && spec.optimistic) queryClient.setQueryData<DatabaseDetail>(key, spec.optimistic(detail, vars))
      const change = spec.rows
      if (change) {
        const context = rowsContext(queryClient, workspaceId, databaseId, timeZone)
        changeRows(queryClient, workspaceId, databaseId, (data, request) => change(data, request, vars, context))
      }
      let row: Snapshot['row']
      if (spec.row?.optimistic) {
        const { id, optimistic } = spec.row
        const one = rowKey(workspaceId, databaseId, id(vars))
        row = [one, queryClient.getQueryData<DatabaseRowDetail>(one)]
        changeCachedRow(queryClient, workspaceId, databaseId, id(vars), (cached) => optimistic(cached, vars))
      }
      return { detail, rows, row }
    },
    onError: (error, _vars, snapshot) => {
      if (snapshot?.detail && spec.optimistic) queryClient.setQueryData(key, snapshot.detail)
      if (spec.rows) for (const [rowsKey, data] of snapshot?.rows ?? []) queryClient.setQueryData(rowsKey, data)
      if (snapshot?.row) queryClient.setQueryData(...snapshot.row)
      void queryClient.invalidateQueries({ queryKey: prefix })
      if (!isPaymentRequired(error)) notify(databaseErrorMessage(error, spec.error))
    },
    onSuccess: (result, vars) => {
      const detail = queryClient.getQueryData<DatabaseDetail>(key)
      if (detail && spec.reconcile) queryClient.setQueryData<DatabaseDetail>(key, spec.reconcile(detail, result, vars))
      const change = spec.reconcileRows
      if (change) {
        const context = rowsContext(queryClient, workspaceId, databaseId, timeZone)
        changeRows(queryClient, workspaceId, databaseId, (data, request) => change(data, request, result, vars, context))
      }
      if (spec.row?.reconcile) {
        const { reconcile } = spec.row
        changeCachedRow(queryClient, workspaceId, databaseId, spec.row.id(vars), (cached) => reconcile(cached, result, vars))
      }
      if (spec.refetch) void queryClient.invalidateQueries({ queryKey: prefix })
    },
  })
}

export function useUpdateValues(databaseId: string, notify: Notify, linkId = '') {
  const { client, workspaceId } = useOrbit()
  return useDatabaseWrite<{ rowId: string; values: Record<string, unknown> }, DatabaseRow>(databaseId, linkId, notify, {
    request: ({ rowId, values }) => api.saveValues(client, workspaceId, databaseId, rowId, values),
    rows: (data, request, { rowId, values }, context) => placeChangedRow(data, request, rowId, (row) => ({ ...row, values: patchValues(row.values, values) }), context),
    row: { id: ({ rowId }) => rowId, optimistic: (row, { values }) => ({ ...row, values: patchValues(row.values, values) }), reconcile: (_cached, row) => row },
    // A write's row has no gallery preview (only reads of a gallery send one): the cached one stays.
    reconcileRows: (data, request, row, _vars, context) => placeChangedRow(data, request, row.id, (cached) => ({ ...row, position: cached.position, preview: cached.preview }), context),
    error: 'Could not save the value.',
  })
}

/** A new row: the view that made it pins it where it was added (`useCreatedRows`), until the view changes. */
export function useCreateRow(databaseId: string, notify: Notify, linkId = '') {
  const { client, workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  return useDatabaseWrite<CreateDatabaseRowBody, DatabaseRow>(databaseId, linkId, notify, {
    request: async (body) => {
      const row = await api.addRow(client, workspaceId, databaseId, body)
      rememberCreatedRow(queryClient, workspaceId, databaseId, row)
      // The row page that opens it shows the row at once.
      queryClient.setQueryData<DatabaseRowDetail>(rowKey(workspaceId, databaseId, row.id), { row, related_pages: {} })
      return row
    },
    reconcile: (detail) => ({ ...detail, database: { ...detail.database, row_count: detail.database.row_count + 1 } }),
    error: 'Could not add the row.',
  })
}

function useUpdateView(databaseId: string, linkId: string, notify: Notify) {
  const { client, workspaceId } = useOrbit()
  return useDatabaseWrite<{ viewId: string; config: ViewConfig }, DatabaseDetail['views'][number]>(databaseId, linkId, notify, {
    request: ({ viewId, config }) => api.saveView(client, workspaceId, databaseId, linkId, viewId, config),
    optimistic: (detail, { viewId, config }) => ({ ...detail, views: detail.views.map((view) => (view.id === viewId ? { ...view, config } : view)) }),
    reconcile: (detail, saved) => ({ ...detail, views: detail.views.map((view) => (view.id === saved.id ? saved : view)) }),
    error: 'Could not save the view.',
  })
}

/** A select, multi-select or status property's options (a created option); the refetch brings the saved config. */
export function useSaveOptions(databaseId: string, notify: Notify) {
  const { client, workspaceId } = useOrbit()
  return useDatabaseWrite<{ propertyId: string; config: Record<string, unknown>; options: SelectOption[] }, void>(databaseId, '', notify, {
    request: ({ propertyId, config, options }) => api.saveOptions(client, workspaceId, databaseId, propertyId, config, options),
    refetch: true,
    error: 'Could not change the property.',
  })
}

/**
 * The view config drafts of one database (spec D1). A viewer who may change views saves each change for everyone
 * after 500 ms (leaving the screen saves at once); anyone else keeps it on this device until Reset.
 */
export function useViewDrafts(databaseId: string, linkId: string, canSave: boolean, notify: Notify) {
  const updateView = useUpdateView(databaseId, linkId, notify)
  const [drafts, setDrafts] = useState<Readonly<Record<string, ViewConfig>>>({})
  const pending = useRef(new Map<string, { config: ViewConfig; timer: ReturnType<typeof setTimeout> }>())
  const save = (viewId: string) => {
    const entry = pending.current.get(viewId)
    if (!entry) return
    clearTimeout(entry.timer)
    pending.current.delete(viewId)
    updateView.mutate({ viewId, config: entry.config }, { onSettled: () => setDrafts((current) => (current[viewId] === entry.config ? omit(current, viewId) : current)) })
  }
  const saveRef = useRef(save)
  useEffect(() => {
    saveRef.current = save
  })
  useEffect(() => {
    const queued = pending.current
    return () => {
      for (const viewId of [...queued.keys()]) saveRef.current(viewId)
    }
  }, [])
  return {
    drafts,
    change: (viewId: string, config: ViewConfig) => {
      setDrafts((current) => ({ ...current, [viewId]: config }))
      if (!canSave) return
      const queued = pending.current.get(viewId)
      if (queued) clearTimeout(queued.timer)
      pending.current.set(viewId, { config, timer: setTimeout(() => saveRef.current(viewId), SAVE_DELAY_MS) })
    },
    reset: (viewId: string) => setDrafts((current) => omit(current, viewId)),
  }
}

function omit<T>(record: Readonly<Record<string, T>>, key: string): Record<string, T> {
  const { [key]: _removed, ...rest } = record
  return rest
}
