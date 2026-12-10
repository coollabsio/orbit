import { expect, test } from 'bun:test'
import type { DatabaseRow, DatabaseRowPage } from '@orbit/api/generated/types.gen'
import { FIRST_PAGE, dropRows, movedPosition, nextPageParam, pageToLoad, placeRow, previousPageParam, queryConfig, rowAt, rowWindow, type PageParam, type RowPages, type RowsRequest } from './pages'
import { ctx, database, row } from './testing'
import { parseRow } from './values'
import { repairConfig } from './view'

const page = (rows: DatabaseRow[], next: string | null, total: number): DatabaseRowPage => ({ rows, next_cursor: next, total, related_pages: {} })
const ids = (data: RowPages) => data.pages.map((one) => one.rows.map((candidate) => candidate.id))
const model = { properties: database.properties, ctx }

test('the cursor chain goes back to a page that maxPages dropped', () => {
  const second = nextPageParam(page([], 'c1', 3), [], FIRST_PAGE)!
  const third = nextPageParam(page([], 'c2', 3), [], second)!
  expect(third).toEqual({ cursor: 'c2', index: 2, prev: { cursor: 'c1', index: 1, prev: FIRST_PAGE } })
  expect(previousPageParam(page([], null, 3), [], third)).toEqual(second)
  expect(previousPageParam(page([], 'c1', 3), [], FIRST_PAGE)).toBeUndefined()
  expect(nextPageParam(page([], null, 3), [], third)).toBeUndefined()
})

test('a query config leaves out what only lays the view out', () => {
  const config = repairConfig(
    { id: 'v', name: 'T', type: 'table', position: 0, config: { wrap_cells: true, columns: [{ property_id: 'p-num', width: 340 }], calculations: { 'p-num': 'sum' } } },
    database.properties,
  )
  const plain = queryConfig(config, { search: '' })
  expect(plain).toEqual({ filter: { op: 'and', children: [] }, sorts: [], group_by: null, sub_group_by: null })
  const wider = repairConfig({ id: 'v', name: 'T', type: 'table', position: 0, config: { columns: [{ property_id: 'p-num', width: 120 }] } }, database.properties)
  expect(queryConfig(wider, { search: 'x' })).toEqual(queryConfig(config, { search: 'x' }))
  expect(queryConfig(config, { search: '', calculations: true }).calculations).toEqual({ 'p-num': 'sum' })
})

const a = row('a', 10, 'A', { 'p-sel': 'o-a' })
const b = row('b', 20, 'B', { 'p-sel': 'o-a' })
const c = row('c', 30, 'C', { 'p-sel': 'o-b' })
const column = (key: string | null): RowsRequest => ({ view_id: 'v', config: { group_by: 'p-sel', sorts: [] }, group: { key }, limit: 50 })
const pages = (rows: DatabaseRow[], next: string | null = null, param: PageParam = FIRST_PAGE): RowPages => ({ pages: [page(rows, next, rows.length)], pageParams: [param] })

test('a card moved to another column leaves its column and joins the other in manual order', () => {
  const moved = { ...b, values: { 'p-sel': 'o-b' }, position: 25 }
  const from = placeRow(pages([a, b]), column('o-a'), moved, model)
  const to = placeRow(pages([c]), column('o-b'), moved, model)
  expect(ids(from)).toEqual([['a']])
  expect(from.pages[0]!.total).toBe(1)
  expect(ids(to)).toEqual([['b', 'c']])
  expect(to.pages[0]!.total).toBe(2)
})

test('a row moved in manual order takes its new place; a table that never loaded it stays as it is', () => {
  const table: RowsRequest = { view_id: 'v', config: { sorts: [] }, limit: 100 }
  expect(ids(placeRow(pages([a, b, c]), table, { ...a, position: 25 }, model))).toEqual([['b', 'a', 'c']])
  const other = row('z', 5, 'Z', {})
  expect(placeRow(pages([a, b]), table, other, model)).toEqual(pages([a, b]))
})

test('a card whose place is past the loaded pages leaves them', () => {
  const late = { ...c, values: { 'p-sel': 'o-a' } }
  expect(ids(placeRow(pages([a, b], 'more'), column('o-a'), late, model))).toEqual([['a', 'b']])
  expect(ids(placeRow(pages([a, b]), column('o-a'), late, model))).toEqual([['a', 'b', 'c']])
})

test('a card that joins a sorted column is placed by the sorts', () => {
  const sorted: RowsRequest = { ...column('o-a'), config: { group_by: 'p-sel', sorts: [{ property_id: 'p-title', direction: 'desc' }] } }
  const joined = { ...c, values: { 'p-sel': 'o-a' } }
  expect(ids(placeRow(pages([b, a]), sorted, joined, model))).toEqual([['c', 'b', 'a']])
})

test('trashed rows leave the pages and the total', () => {
  const data = { pages: [page([a, b], 'c1', 3), page([c], null, 3)], pageParams: [FIRST_PAGE, nextPageParam(page([], 'c1', 3), [], FIRST_PAGE)!] }
  const next = dropRows(data, new Set(['b', 'x']))
  expect(ids(next)).toEqual([['a'], ['c']])
  expect(next.pages.map((one) => one.total)).toEqual([2, 2])
})

test('a moved row sits between its neighbors in manual order', () => {
  expect(movedPosition([a, b, c], 'c', 'a')).toBe(15)
  expect(movedPosition([a, b, c], 'a', 'c')).toBe(31)
  expect(movedPosition([a, b, c], 'b', null)).toBe(-1)
})

test('a window places the loaded pages at their offset, with pinned rows first or last', () => {
  const parsed = [a, b].map((one) => parseRow(one, database.properties))
  const param = { cursor: 'c3', index: 3, prev: null }
  const data = pages([a, b], 'c4', param)
  data.pages[0]!.total = 10
  const fresh = parseRow(row('n', 99, 'New', {}), database.properties)
  const window = rowWindow(data, parsed, [{ id: 'n', at: 'top' }], [fresh], 2)
  expect(window.count).toBe(11)
  expect([0, 6, 7, 8, 10].map((index) => rowAt(window, index)?.id ?? null)).toEqual(['n', null, 'a', 'b', null])
  expect(pageToLoad(window, 8, 9, 0)).toBe('next')
  expect(pageToLoad(window, 7, 7, 0)).toBe('previous')
  const ended = rowWindow({ ...data, pages: [{ ...data.pages[0]!, next_cursor: null }] }, parsed, [{ id: 'a', at: 'bottom' }], [], 2)
  expect(ended.count).toBe(8)
  expect([6, 7].map((index) => rowAt(ended, index)?.id)).toEqual(['b', 'a'])
  expect(pageToLoad(ended, 6, 7, 0)).toBe('previous')
})
