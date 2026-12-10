import type { DatabaseQueryBody, DatabaseRelatedPage, DatabaseRow, DatabaseRowPage, DatabaseViewConfig } from '@orbit/api/generated/types.gen'
import { groupIdsOf } from './board'
import { sortRows } from './sort'
import type { Property, Row, ViewConfig, ViewContext } from './types'
import { laneable } from './view'
import { parseRow } from './values'

/** Pages a scrolled list keeps (spec 4.4): at most 1,000 rows in memory at 100 rows a page. */
export const MAX_PAGES = 10
export const PAGE_ROWS = 100

/**
 * A page's place in its cursor chain: `index` counts pages from the top, `prev` is the param of the page before it.
 * The server's cursor only goes forward, so the chain is how a list scrolls back to pages that `maxPages` dropped.
 */
export type PageParam = { cursor: string | null; index: number; prev: PageParam | null }

export const FIRST_PAGE: PageParam = { cursor: null, index: 0, prev: null }

export function nextPageParam(page: DatabaseRowPage, _pages: unknown, param: PageParam): PageParam | undefined {
  return page.next_cursor ? { cursor: page.next_cursor, index: param.index + 1, prev: param } : undefined
}

export function previousPageParam(_page: DatabaseRowPage, _pages: unknown, param: PageParam): PageParam | undefined {
  return param.prev ?? undefined
}

/** The loaded pages of one query, as TanStack Query's `InfiniteData` holds them. */
export type RowPages = { pages: DatabaseRowPage[]; pageParams: PageParam[] }

/** One query of `POST …/query` without its cursor: the cache key of its pages. */
export type RowsRequest = Omit<DatabaseQueryBody, 'cursor'> & { limit: number }

/**
 * The part of a view config a query reads. Widths, wrapping, zoom, calendar mode, card size and the form never change
 * the rows, so a resize keeps the loaded pages. The columns and card properties only choose what a search reads.
 * `groups`: the board's column order and hidden groups (only its counts read them). `calculations`: the footer.
 */
export function queryConfig(config: ViewConfig, options: { search: string; groups?: boolean; calculations?: boolean }): DatabaseViewConfig {
  const searched = options.search.trim() !== ''
  return {
    filter: config.filter,
    sorts: config.sorts,
    group_by: config.group_by,
    sub_group_by: config.sub_group_by,
    ...(options.groups
      ? {
          group_order: config.group_order,
          hidden_groups: config.hidden_groups,
          sub_group_order: config.sub_group_order,
          hidden_sub_groups: config.hidden_sub_groups,
          hide_empty_groups: config.hide_empty_groups,
        }
      : {}),
    ...(searched
      ? {
          columns: [...config.columns]
            .sort((a, b) => a.property_id.localeCompare(b.property_id))
            .map((column) => ({ property_id: column.property_id, width: 200, hidden: column.hidden })),
          card_properties: [...config.card_properties].sort(),
          ...(config.table_columns ? { table_columns: [...config.table_columns].sort() } : {}),
        }
      : {}),
    ...(options.calculations ? { calculations: config.calculations } : {}),
    ...(config.date_property_id ? { date_property_id: config.date_property_id } : {}),
    ...(config.start_property_id ? { start_property_id: config.start_property_id } : {}),
    ...(config.end_property_id ? { end_property_id: config.end_property_id } : {}),
    ...(config.card_preview !== undefined ? { card_preview: config.card_preview } : {}),
  }
}

/** Every loaded row, in order. */
export function loadedRows(data: RowPages | undefined): DatabaseRow[] {
  return data ? data.pages.flatMap((page) => page.rows) : []
}

/** The related pages of every loaded page, for relation titles. */
export function relatedPagesOf(data: RowPages | undefined): Record<string, DatabaseRelatedPage> {
  return Object.assign({}, ...(data?.pages.map((page) => page.related_pages) ?? []))
}

function withPageRows(data: RowPages, change: (rows: DatabaseRow[]) => DatabaseRow[], totalDelta = 0): RowPages {
  return { ...data, pages: data.pages.map((page) => ({ ...page, rows: change(page.rows), total: Math.max(0, page.total + totalDelta) })) }
}

/** The row `rowId` changed where it is loaded; the pages stay as they are when it is not. */
export function patchRow(data: RowPages, rowId: string, change: (row: DatabaseRow) => DatabaseRow): RowPages {
  if (!data.pages.some((page) => page.rows.some((row) => row.id === rowId))) return data
  return withPageRows(data, (rows) => rows.map((row) => (row.id === rowId ? change(row) : row)))
}

/** The pages without the rows `ids` (trashed); `total` counts the ones that were loaded. */
export function dropRows(data: RowPages, ids: ReadonlySet<string>): RowPages {
  const removed = loadedRows(data).filter((row) => ids.has(row.id)).length
  if (removed === 0) return data
  return withPageRows(data, (rows) => rows.filter((row) => !ids.has(row.id)), -removed)
}

/** What `placeRow` needs to know of the database: its properties and the viewer, for groups and sorts. */
export type RowModel = { properties: readonly Property[]; ctx: ViewContext }

/**
 * Whether a board query (`group`) holds `row`: the row is in its column, and in its lane when it has one. Other
 * queries hold every row they loaded: a row that stops matching the filter stays until the next fetch (spec OQ-3).
 */
function inGroup(row: Row, request: RowsRequest, properties: readonly Property[]): boolean {
  const group = request.group
  if (!group) return true
  const byId = new Map(properties.map((property) => [property.id, property]))
  const column = byId.get(request.config?.group_by ?? '')
  if (!laneable(column) || !groupIdsOf(row, column).includes(group.key)) return false
  if (group.lane === undefined) return true
  const lane = byId.get(request.config?.sub_group_by ?? '')
  return laneable(lane) && groupIdsOf(row, lane).includes(group.lane)
}

const byPosition = (a: DatabaseRow, b: DatabaseRow) => a.position - b.position || a.id.localeCompare(b.id)

/**
 * The pages with `row` (its new values or position) where the query shows it. A board column drops a card that left it
 * and takes one that joined it. A row whose place moved (manual order: its position; with sorts: a card that joined)
 * goes to its new place, or leaves the pages when that place is outside the loaded window.
 */
export function placeRow(data: RowPages, request: RowsRequest, row: DatabaseRow, model: RowModel): RowPages {
  const flat = loadedRows(data)
  const at = flat.findIndex((candidate) => candidate.id === row.id)
  const belongs = inGroup(parseRow(row, model.properties), request, model.properties)
  if (!belongs) return at === -1 ? data : dropRows(data, new Set([row.id]))
  const sorts = request.config?.sorts ?? []
  const moved = at !== -1 && flat[at]!.position !== row.position
  if (at !== -1 && !(moved && sorts.length === 0)) return patchRow(data, row.id, () => row)
  if (at === -1 && !request.group) return data
  const others = flat.filter((candidate) => candidate.id !== row.id)
  let order: DatabaseRow[]
  if (sorts.length === 0) {
    order = [...others]
    const index = order.findIndex((candidate) => byPosition(candidate, row) > 0)
    order.splice(index === -1 ? order.length : index, 0, row)
  } else {
    const raw = new Map([...others, row].map((candidate) => [candidate.id, candidate]))
    const parsed = [...raw.values()].map((candidate) => parseRow(candidate, model.properties))
    order = sortRows(parsed, sorts, model.properties, model.ctx).map((candidate) => raw.get(candidate.id)!)
  }
  const index = order.findIndex((candidate) => candidate.id === row.id)
  const hasNext = data.pages.at(-1)?.next_cursor != null
  const outside = (index === 0 && (data.pageParams[0]?.index ?? 0) > 0) || (index === order.length - 1 && hasNext)
  if (outside) order.splice(index, 1)
  return splitPages(data, order, (at === -1 ? 0 : -1) + (outside ? 0 : 1))
}

/** `order` back in the pages: each page keeps its length, the last one takes what is left. */
function splitPages(data: RowPages, order: DatabaseRow[], totalDelta: number): RowPages {
  let start = 0
  const pages = data.pages.map((page, index) => {
    const end = index === data.pages.length - 1 ? order.length : Math.min(order.length, start + page.rows.length)
    const rows = order.slice(start, end)
    start = end
    return { ...page, rows, total: Math.max(0, page.total + totalDelta) }
  })
  return { ...data, pages }
}

/**
 * The position a moved row takes in manual order: between `afterRowId` and the next loaded row, or before the first
 * loaded row (`null`). Only the cache uses it; the next fetch brings the server's position.
 */
export function movedPosition(loaded: readonly DatabaseRow[], rowId: string, afterRowId: string | null): number {
  const others = loaded.filter((row) => row.id !== rowId)
  if (afterRowId === null) return Math.min(0, ...others.map((row) => row.position)) - 1
  const after = others.find((row) => row.id === afterRowId)
  if (!after) return Number.NaN
  const next = Math.min(...others.filter((row) => row.position > after.position).map((row) => row.position))
  return Number.isFinite(next) ? (after.position + next) / 2 : after.position + 1
}

/**
 * The rows a list shows around the loaded window: `count` slots, the loaded rows from `offset`. Rows created in this
 * view (`pinned`) show first (`top`) or last (`bottom`) and leave their place in the pages.
 */
export type RowWindow = { count: number; top: Row[]; offset: number; rows: Row[]; bottom: Row[]; hasNext: boolean; hasPrevious: boolean }

export type Pin = { id: string; at: 'top' | 'bottom' }

export function rowWindow(data: RowPages | undefined, rows: readonly Row[], pins: readonly Pin[], created: readonly Row[], limit: number): RowWindow {
  const pinned = new Set(pins.map((pin) => pin.id))
  const loaded = new Map(rows.map((row) => [row.id, row]))
  const createdById = new Map(created.map((row) => [row.id, row]))
  const pick = (at: Pin['at']) => pins.filter((pin) => pin.at === at).flatMap((pin) => loaded.get(pin.id) ?? createdById.get(pin.id) ?? [])
  const top = pick('top')
  const bottom = pick('bottom')
  const natural = rows.filter((row) => !pinned.has(row.id))
  const found = rows.length - natural.length
  const offset = (data?.pageParams[0]?.index ?? 0) * limit
  const hasNext = data?.pages.at(-1)?.next_cursor != null
  const hasPrevious = (data?.pageParams[0]?.index ?? 0) > 0
  const total = data?.pages[0]?.total ?? 0
  const naturalCount = hasNext ? Math.max(total - found, offset + natural.length) : offset + natural.length
  return { count: top.length + naturalCount + bottom.length, top, offset, rows: natural, bottom, hasNext, hasPrevious }
}

/** The row in slot `index` of a window; `null` for a slot whose page is not loaded. */
export function rowAt(window: RowWindow, index: number): Row | null {
  if (index < window.top.length) return window.top[index] ?? null
  const natural = index - window.top.length
  const naturalCount = window.count - window.top.length - window.bottom.length
  if (natural >= naturalCount) return window.bottom[natural - naturalCount] ?? null
  return window.rows[natural - window.offset] ?? null
}

/** Every row a window holds, in its order (the peek's previous and next, the checked rows). */
export function windowRows(window: RowWindow): Row[] {
  return [...window.top, ...window.rows, ...window.bottom]
}

/**
 * Which page to load for the slots `start..end` on screen: the next one when they reach within `margin` of the
 * loaded end, the previous one near the loaded start.
 */
export function pageToLoad(window: RowWindow, start: number, end: number, margin = 20): 'next' | 'previous' | null {
  const first = window.top.length + window.offset
  const last = first + window.rows.length
  if (window.hasNext && end + margin >= last) return 'next'
  if (window.hasPrevious && start - margin <= first) return 'previous'
  return null
}
