import { createOrbitClient } from '@orbit/api/client'
import type { DatabaseDetail, DatabaseQueryBody, DatabaseRow, DatabaseRowDetail, DatabaseRowPage } from '@orbit/api/generated/types.gen'
import { loadedRows, type RowPages, type RowsRequest } from '@orbit/database/pages'
import { properties, row } from '@orbit/database/testing'
import { QueryClient } from '@tanstack/react-query'
import { expect, test } from 'bun:test'

import {
  byStartDate,
  createdOptions,
  fetchPage,
  isInvalidCursor,
  patchCachedRow,
  placeChangedRow,
  rememberCreatedRow,
  restartRefusedPages,
  rowKey,
  rowPagesOptions,
  rowsContext,
  rowsKey,
  changeRows,
  titleSearchRequest,
  viewRequest,
} from './database-rows'
import { keys, workspaceDataKeys } from './keys'

/** `POST …/query` of database `d1` over `rows`: a board `group` keeps its column's rows, the cursor is an offset. */
function fakeServer(initial: DatabaseRow[]) {
  let rows = initial
  const bodies: DatabaseQueryBody[] = []
  const client = createOrbitClient({
    baseUrl: 'https://orbit.test',
    token: () => 'secret',
    fetch: async (request) => {
      const body = (await request.json()) as DatabaseQueryBody
      bodies.push(body)
      if (body.cursor === 'stale') return Response.json(
          { type: 'about:blank', title: 'Bad cursor', status: 400, code: 'invalid_cursor', detail: 'The cursor is from another query.', instance: '/query', request_id: 'r1' },
          { status: 400, headers: { 'content-type': 'application/problem+json' } },
        )
      const matching = body.group ? rows.filter((candidate) => candidate.values['p-sel'] === body.group!.key) : rows
      const offset = Number(body.cursor ?? 0)
      const limit = body.limit ?? 100
      const page: DatabaseRowPage = {
        rows: matching.slice(offset, offset + limit),
        next_cursor: offset + limit < matching.length ? String(offset + limit) : null,
        total: matching.length,
        related_pages: {},
      }
      return Response.json(page)
    },
  })
  return { client, bodies, replace: (next: DatabaseRow[]) => (rows = next) }
}

const ids = (data: RowPages | undefined) => (data ? data.pages.map((page) => page.rows.map((candidate) => candidate.id)) : null)
const five = ['a', 'b', 'c', 'd', 'e'].map((id, index) => row(id, index * 10, id.toUpperCase(), { 'p-sel': index < 3 ? 'o-a' : 'o-b' }))
const request: RowsRequest = { view_id: 'v1', config: { sorts: [] }, tz: 'UTC', limit: 2 }

test('a view loads its rows a page at a time, each page sending the cursor of the one before', async () => {
  const server = fakeServer(five)
  const queryClient = new QueryClient()
  const data = await queryClient.fetchInfiniteQuery({ ...rowPagesOptions(server.client, 'w1', 'd1', request), pages: 3 })
  expect(ids(data)).toEqual([['a', 'b'], ['c', 'd'], ['e']])
  expect(data.pages.map((page) => page.total)).toEqual([5, 5, 5])
  expect(server.bodies.map((body) => body.cursor ?? null)).toEqual([null, '2', '4'])
  expect(server.bodies[0]).toEqual({ view_id: 'v1', config: { sorts: [] }, tz: 'UTC', limit: 2 })
})

test('a workspace change refetches every loaded page of the database, in order', async () => {
  const server = fakeServer(five)
  const queryClient = new QueryClient()
  const options = rowPagesOptions(server.client, 'w1', 'd1', request)
  await queryClient.fetchInfiniteQuery({ ...options, pages: 2 })
  server.replace([row('z', -10, 'Z', { 'p-sel': 'o-a' }), ...five])
  server.bodies.length = 0
  const databases = workspaceDataKeys('w1').find((key) => key[0] === 'database')!
  await queryClient.refetchQueries({ queryKey: databases })
  expect(ids(queryClient.getQueryData<RowPages>(options.queryKey))).toEqual([['z', 'a'], ['b', 'c']])
  expect(server.bodies.map((body) => body.cursor ?? null)).toEqual([null, '2'])
})

test('a 400 invalid_cursor is told apart from other failures, so the list starts again from the top', async () => {
  const server = fakeServer(five)
  const failure = await fetchPage(server.client, 'w1', 'd1', request, 'stale').catch((error: unknown) => error)
  expect(isInvalidCursor(failure)).toBe(true)
  expect(isInvalidCursor(new Error('offline'))).toBe(false)
})

test('a refused cursor starts the pages over once per query, then keeps the loaded rows', async () => {
  const server = fakeServer(five)
  const queryClient = new QueryClient()
  const options = rowPagesOptions(server.client, 'w1', 'd1', request)
  const refused = await fetchPage(server.client, 'w1', 'd1', request, 'stale').catch((error: unknown) => error)
  const restarted = new Set<string>()
  await queryClient.fetchInfiniteQuery(options)
  expect(restartRefusedPages(queryClient, options.queryKey, refused, restarted)).toBe(true)
  expect(queryClient.getQueryData(options.queryKey)).toBeUndefined()
  await queryClient.fetchInfiniteQuery(options)
  expect(restartRefusedPages(queryClient, options.queryKey, refused, restarted)).toBe(false)
  expect(ids(queryClient.getQueryData<RowPages>(options.queryKey))).toEqual([['a', 'b']])
  expect(restartRefusedPages(queryClient, options.queryKey, new Error('offline'), new Set())).toBe(false)
})

test('a card moved to another column leaves its column at once and joins the other', async () => {
  const server = fakeServer(five)
  const queryClient = new QueryClient()
  const detail: DatabaseDetail = { database: { id: 'd1', title: 'Board', icon: null, locked: false, row_count: 5 }, properties, views: [] }
  queryClient.setQueryData(keys.database('w1', 'd1'), detail)
  const column = (key: string): RowsRequest => ({ view_id: 'v1', config: { group_by: 'p-sel', sorts: [] }, group: { key }, tz: 'UTC', limit: 50 })
  await queryClient.fetchInfiniteQuery(rowPagesOptions(server.client, 'w1', 'd1', column('o-a')))
  await queryClient.fetchInfiniteQuery(rowPagesOptions(server.client, 'w1', 'd1', column('o-b')))
  const context = rowsContext(queryClient, 'w1', 'd1', 'UTC')
  changeRows(queryClient, 'w1', 'd1', (data, rowsRequest) => placeChangedRow(data, rowsRequest, 'b', (cached) => ({ ...cached, values: { 'p-sel': 'o-b' } }), context))
  const cell = (key: string) => queryClient.getQueryData<RowPages>(rowsKey('w1', 'd1', column(key)))
  expect(ids(cell('o-a'))).toEqual([['a', 'c']])
  expect(cell('o-a')!.pages[0]!.total).toBe(2)
  expect(ids(cell('o-b'))).toEqual([['b', 'd', 'e']])
  expect(cell('o-b')!.pages[0]!.total).toBe(3)
})

test('a renamed row page changes its title in its own query and in each loaded page that holds it', async () => {
  const server = fakeServer(five)
  const queryClient = new QueryClient()
  const detail: DatabaseDetail = { database: { id: 'd1', title: 'Board', icon: null, locked: false, row_count: 5 }, properties, views: [] }
  queryClient.setQueryData(keys.database('w1', 'd1'), detail)
  queryClient.setQueryData<DatabaseRowDetail>(rowKey('w1', 'd1', 'c'), { row: five[2]!, related_pages: {} })
  const options = rowPagesOptions(server.client, 'w1', 'd1', request)
  await queryClient.fetchInfiniteQuery({ ...options, pages: 2 })
  patchCachedRow(queryClient, 'w1', 'd1', 'c', { title: 'Renamed', icon: '📌' })
  const pages = queryClient.getQueryData<RowPages>(options.queryKey)!
  expect(loadedRows(pages).map((candidate) => `${candidate.id}:${candidate.title}`)).toEqual(['a:A', 'b:B', 'c:Renamed', 'd:D'])
  expect(queryClient.getQueryData<DatabaseRowDetail>(rowKey('w1', 'd1', 'c'))!.row).toMatchObject({ id: 'c', title: 'Renamed', icon: '📌' })
})

test('a row created on this device stays in its query when realtime refetches the database', async () => {
  const queryClient = new QueryClient()
  const options = createdOptions(queryClient, 'w1', 'd1')
  await queryClient.fetchQuery(options)
  rememberCreatedRow(queryClient, 'w1', 'd1', row('n1', 99, 'New', {}))
  await queryClient.refetchQueries({ queryKey: ['database', 'w1'] })
  expect(ids(queryClient.getQueryData<RowPages>(options.queryKey))).toEqual([['n1']])
})

test('a view asks for its filter, sorts and search, without what only lays it out', () => {
  const config = {
    filter: { op: 'and' as const, children: [] },
    sorts: [{ property_id: 'p-num', direction: 'desc' as const }],
    columns: [{ property_id: 'p-num', width: 340 }],
    card_properties: [],
    calculations: { 'p-num': 'sum' as const },
    group_by: null,
    sub_group_by: null,
  }
  expect(viewRequest({ id: 'v1' }, config as never, { linkId: 'l1', search: ' ada ', timeZone: 'Europe/Budapest', calculations: true })).toEqual({
    view_id: 'v1',
    link_id: 'l1',
    config: {
      filter: { op: 'and', children: [] },
      sorts: [{ property_id: 'p-num', direction: 'desc' }],
      group_by: null,
      sub_group_by: null,
      columns: [{ property_id: 'p-num', width: 200, hidden: undefined }],
      card_properties: [],
      calculations: { 'p-num': 'sum' },
    },
    search: 'ada',
    tz: 'Europe/Budapest',
  })
})

test('the phone timeline sorts by its start date first, then by the view', () => {
  const view: RowsRequest = { view_id: 'v1', config: { sorts: [{ property_id: 'p-num', direction: 'desc' }, { property_id: 'p-date', direction: 'desc' }] }, limit: 100 }
  expect(byStartDate(view, 'p-date').config!.sorts).toEqual([
    { property_id: 'p-date', direction: 'asc' },
    { property_id: 'p-num', direction: 'desc' },
  ])
  expect(byStartDate(view, null)).toBe(view)
})

test('a relation picker searches the target database by title only, 50 rows at a time', () => {
  expect(
    titleSearchRequest(
      [
        { id: 'p-text', type: 'text' },
        { id: 'p-title', type: 'title' },
      ],
      ' plan ',
      'UTC',
      50,
    ),
  ).toEqual({
    config: {
      columns: [
        { property_id: 'p-text', width: 200, hidden: true },
        { property_id: 'p-title', width: 200, hidden: false },
      ],
    },
    search: 'plan',
    tz: 'UTC',
    limit: 50,
  })
})
