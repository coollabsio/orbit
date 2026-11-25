import { expect, test } from 'bun:test'
import { groupRows } from '@orbit/database/board'
import { ctx, database, property } from '@orbit/database/testing'
import { filledProperties } from '@orbit/database/values'
import { repairConfig } from '@orbit/database/view'

import { advancedFilterLabel, listProperties, moveTargets, parseTime, pickView, summaryLines } from './database'

const view = database.views[0]!

test('the list shows the first 3 visible properties of the view after the title, in column order', () => {
  const config = repairConfig(
    {
      ...view,
      config: {
        columns: [
          { property_id: 'p-sel' },
          { property_id: 'p-title' },
          { property_id: 'p-text', hidden: true },
          { property_id: 'p-status' },
          { property_id: 'p-num', hidden: true },
          { property_id: 'p-date' },
        ],
      },
    },
    database.properties,
  )
  expect(listProperties(database.properties, config).map((shown) => shown.id)).toEqual(['p-sel', 'p-status', 'p-date'])
})

test('a row shows only the listed properties it has a value for', () => {
  const shown = [property('p-sel'), property('p-num'), property('p-url')]
  const empty = database.rows.find((row) => row.id === 'r3')!
  const cherry = database.rows.find((row) => row.id === 'r4')!
  expect(filledProperties(empty, shown)).toEqual([])
  expect(filledProperties(cherry, shown).map((shown) => shown.id)).toEqual(['p-sel', 'p-num'])
})


test('the chosen view while it exists, else the first by position', () => {
  const views = [
    { id: 'b', name: 'Board', type: 'board' as const, config: {}, position: 1 },
    { id: 'a', name: 'Table', type: 'table' as const, config: {}, position: 0 },
  ]
  expect(pickView(views, 'b')?.id).toBe('b')
  expect(pickView(views, 'gone')?.id).toBe('a')
  expect(pickView(views, null)?.id).toBe('a')
})

test('times are HH:MM on a 24 hour clock', () => {
  expect(parseTime('9:05')).toBe('09:05')
  expect(parseTime(' 23:59 ')).toBe('23:59')
  expect(parseTime('24:00')).toBe(null)
  expect(parseTime('9')).toBe(null)
})

test('the summary formats the server results of visible columns in column order, and waits for a missing one', () => {
  const view = database.views[0]
  const config = repairConfig(
    {
      ...view,
      config: {
        columns: [{ property_id: 'p-num' }, { property_id: 'p-text', hidden: true }],
        calculations: { 'p-title': 'count_all', 'p-num': 'sum', 'p-text': 'count_empty' },
      },
    },
    database.properties,
  )
  expect(summaryLines(database.properties, config, { 'p-num': { raw: 7.5 }, 'p-text': { raw: 1 } }, ctx)).toEqual([
    { id: 'p-num', text: 'Score · Sum 7.5' },
    { id: 'p-title', text: 'Name · Count …' },
  ])
})

test('a filter with groups is named by its rule count', () => {
  expect([advancedFilterLabel(1), advancedFilterLabel(3)]).toEqual(['Advanced filter (1 rule)', 'Advanced filter (3 rules)'])
})

test('a card moves to the counted columns in board order, then to the empty ones the board leaves out, never a hidden one', () => {
  const kind = property('p-sel')
  if (kind.type !== 'select') throw new Error('p-sel is a select')
  const all = groupRows([], kind, { group_order: [], hidden_groups: [] })
  const counted = [
    { key: 'o-b', hidden: false },
    { key: 'o-a', hidden: true },
  ]
  expect(moveTargets(counted, all).map((group) => [group.id, group.option?.name ?? null])).toEqual([
    ['o-b', 'Alpha'],
    [null, null],
    ['o-c', 'Mid'],
  ])
})
