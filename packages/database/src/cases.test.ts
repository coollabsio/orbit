import { describe, expect, test } from 'bun:test'
import boardCases from '../cases/board.json'
import calculateCases from '../cases/calculate.json'
import filterCases from '../cases/filter.json'
import searchCases from '../cases/search.json'
import sortCases from '../cases/sort.json'
import { groupRows, laneRows, type BoardGroup } from './board'
import { calculate, calculationResult, type CalculationResult } from './calculate'
import { matchesFilter } from './filter'
import { sortRows } from './sort'
import { applyView } from './view'
import type {
  Database,
  DatabaseCalculation,
  DatabaseFilterGroup,
  DatabaseProperty,
  DatabaseRelatedPage,
  DatabaseRow,
  DatabaseView,
  DatabaseViewSort,
  GroupProperty,
  LaneProperty,
  ViewConfig,
  ViewContext,
} from './types'
import { parseProperty, parseRow } from './values'

type Fixture = {
  ctx: { user_id: string; now: string; time_zone: string; locale: string; members: Record<string, string> }
  related_pages?: Record<string, DatabaseRelatedPage>
  properties: unknown[]
  rows: unknown[]
}

function load(fixture: Fixture) {
  const properties = (fixture.properties as DatabaseProperty[]).map(parseProperty)
  const rows = (fixture.rows as DatabaseRow[]).map((row) => parseRow(row, properties))
  const ctx: ViewContext = {
    userId: fixture.ctx.user_id,
    now: Date.parse(fixture.ctx.now),
    timeZone: fixture.ctx.time_zone,
    locale: fixture.ctx.locale,
    members: new Map(Object.entries(fixture.ctx.members)),
    relatedPages: fixture.related_pages,
  }
  return { properties, rows, ctx }
}

describe('filter cases shared with the server (cases/filter.json)', () => {
  const { properties, rows, ctx } = load(filterCases as Fixture)
  const byId = new Map(properties.map((property) => [property.id, property]))
  test.each(filterCases.cases.map((item) => [item.name, item] as const))('%s', (_, item) => {
    const filter = item.filter as DatabaseFilterGroup
    const ids = rows.filter((row) => matchesFilter(row, filter, byId, ctx)).map((row) => row.id)
    expect(ids).toEqual(item.expected_ids)
  })
})

describe('sort cases shared with the server (cases/sort.json)', () => {
  const { properties, rows, ctx } = load(sortCases as Fixture)
  test.each(sortCases.cases.map((item) => [item.name, item] as const))('%s', (_, item) => {
    const ids = sortRows(rows, item.sorts as DatabaseViewSort[], properties, ctx).map((row) => row.id)
    expect(ids).toEqual(item.expected_ids)
  })
})

describe('search cases shared with the server (cases/search.json)', () => {
  const { properties, rows, ctx } = load(searchCases as Fixture)
  const database = { properties, rows } as unknown as Database
  test.each(searchCases.cases.map((item) => [item.name, item] as const))('%s', (_, item) => {
    const view = { type: item.view.type, config: item.view.config } as unknown as DatabaseView
    const ids = applyView(database, view, item.search, ctx).map((row) => row.id)
    expect(ids).toEqual(item.expected_ids)
  })
})

type BoardCase = {
  name: string
  group_by: string
  sub_group_by?: string
  config: Partial<ViewConfig>
  groups: unknown
  lanes?: unknown
}

describe('board cases shared with the server (cases/board.json)', () => {
  const { properties, rows, ctx } = load(boardCases as Fixture)
  const cases = boardCases.cases as BoardCase[]
  const group = ({ id, rows, hidden }: BoardGroup) => ({ key: id, ids: rows.map((row) => row.id), hidden })
  const property = (id: string | undefined) => properties.find((property) => property.id === id)
  test.each(cases.map((item) => [item.name, item] as const))('%s', (_, item) => {
    const config = { group_order: [], hidden_groups: [], sub_group_order: [], hidden_sub_groups: [], ...item.config }
    const columns = property(item.group_by) as GroupProperty
    expect(groupRows(rows, columns, config, ctx.members).map(group) as unknown).toEqual(item.groups)
    const laneProperty = property(item.sub_group_by) as LaneProperty | undefined
    if (!laneProperty) return
    const lanes = laneRows(rows, columns, laneProperty, config, ctx.members)
    expect(lanes.map((lane) => ({ ...group(lane), columns: lane.columns.map(group) })) as unknown).toEqual(item.lanes)
  })
})

type CalculateCase = {
  name: string
  property_id: string
  calculation: DatabaseCalculation
  row_ids?: string[]
  expected: CalculationResult
  expected_text: string
}

describe('calculate cases shared with the server (cases/calculate.json)', () => {
  const { properties, rows, ctx } = load(calculateCases as Fixture)
  const cases = calculateCases.cases as CalculateCase[]
  test.each(cases.map((item) => [item.name, item] as const))('%s', (_, item) => {
    const property = properties.find((candidate) => candidate.id === item.property_id)!
    const over = item.row_ids ? item.row_ids.map((id) => rows.find((row) => row.id === id)!) : rows
    expect(calculationResult(over, property, item.calculation, ctx)).toEqual(item.expected)
    expect(calculate(over, property, item.calculation, ctx).value).toBe(item.expected_text)
  })
})
