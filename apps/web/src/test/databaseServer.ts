import type { DatabaseDetail, DatabaseQueryBody, DatabaseRowPage } from '@orbit/api/generated/types.gen'
import { groupIdsOf, groupRows, laneRows } from '@orbit/database/board'
import { calculationResult } from '@orbit/database/calculate'
import type { DatabaseCalculation, ViewContext } from '@orbit/database/types'
import { parseDatabase } from '@orbit/database/values'
import { applyView, groupable, laneable, repairConfig } from '@orbit/database/view'

const ctx: ViewContext = { userId: 'u1', now: 0, timeZone: 'UTC', locale: 'en-US', members: new Map() }

/**
 * `POST …/query` of a test database, answered by the client engine of `@orbit/database` (the server's shared cases
 * hold the two to the same results). The cursor is the offset of the next page.
 */
export function answerQuery(detail: DatabaseDetail, body: DatabaseQueryBody, members: ReadonlyMap<string, string> = ctx.members): DatabaseRowPage {
  const database = parseDatabase(detail)
  const view = detail.views.find((candidate) => candidate.id === body.view_id) ?? { id: '', name: '', type: 'table' as const, position: 0, config: {} }
  const merged = { ...view, config: body.config ?? view.config }
  const config = repairConfig(merged, database.properties)
  let rows = applyView(database, merged, body.search ?? '', { ...ctx, members })
  const groupBy = database.properties.find((property) => property.id === config.group_by)
  const lane = database.properties.find((property) => property.id === config.sub_group_by)
  if (body.group && laneable(groupBy)) {
    const { key, lane: laneKey } = body.group
    rows = rows.filter((row) => groupIdsOf(row, groupBy).includes(key) && (laneKey === undefined || (laneable(lane) && groupIdsOf(row, lane).includes(laneKey))))
  }
  const offset = Number(body.cursor ?? 0)
  const limit = body.limit ?? 100
  const page = rows.slice(offset, offset + limit)
  const first = !body.cursor
  const calculations = Object.entries(config.calculations).flatMap(([id, fn]) => {
    const property = database.properties.find((candidate) => candidate.id === id)
    return property ? [[id, calculationResult(rows, property, fn as DatabaseCalculation, ctx)] as const] : []
  })
  return {
    rows: page.map((row) => detail.rows.find((raw) => raw.id === row.id)!),
    next_cursor: offset + limit < rows.length ? String(offset + limit) : null,
    total: rows.length,
    related_pages: detail.related_pages ?? {},
    ...(first && calculations.length > 0 ? { calculations: Object.fromEntries(calculations) } : {}),
    ...(first && !body.group && groupable(groupBy)
      ? {
          groups: groupRows(rows, groupBy, config, members).map((group) => ({ key: group.id, count: group.rows.length, hidden: group.hidden })),
          ...(laneable(lane)
            ? {
                lanes: laneRows(rows, groupBy, lane, config, members).map((one) => ({
                  key: one.id,
                  count: one.rows.length,
                  hidden: one.hidden,
                  columns: one.columns.map((column) => ({ key: column.id, count: column.rows.length })),
                })),
              }
            : {}),
        }
      : {}),
  }
}

/** Whether a fake server's request is a rows query (tests that count writes leave them out). */
export function isQuery(request: { method: string; path: string }): boolean {
  return request.method === 'POST' && request.path.endsWith('/query')
}
