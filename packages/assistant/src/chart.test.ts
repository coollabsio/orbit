import { expect, test } from 'bun:test'
import { axisLabel, chartLabel, chartPoints, chartTable, compactNumber, donutSlices, niceTicks, wholeValues, type ChartSpec } from './chart'

const byStatus: ChartSpec = {
  kind: 'bar',
  title: 'Open tasks by status',
  x: 'status',
  series: [{ key: 'count', label: 'Tasks' }],
  rows: [
    { status: 'Todo', count: 4 },
    { status: 'In progress', count: '2' },
    { status: null, count: null },
  ],
}

test('points read numbers, numeric text and gaps, and name an empty x', () => {
  expect(chartPoints(byStatus)).toEqual([
    { x: 'Todo', values: [4] },
    { x: 'In progress', values: [2] },
    { x: 'None', values: [0] },
  ])
})

test('a donut keeps the first series, drops empty slices and sorts the largest first', () => {
  const slices = donutSlices({ ...byStatus, kind: 'donut', rows: [{ status: 'A', count: 1 }, { status: 'B', count: 5 }, { status: 'C', count: 0 }] })
  expect(slices).toEqual([
    { label: 'B', value: 5, other: false },
    { label: 'A', value: 1, other: false },
  ])
})

test('a donut of more than six slices folds the smallest into Other', () => {
  const rows = [9, 8, 7, 6, 5, 4, 3].map((count, i) => ({ status: `S${i}`, count }))
  const slices = donutSlices({ ...byStatus, kind: 'donut', rows })
  expect(slices.map((s) => s.label)).toEqual(['S0', 'S1', 'S2', 'S3', 'S4', 'Other'])
  expect(slices[5]).toEqual({ label: 'Other', value: 7, other: true })
  expect(donutSlices({ ...byStatus, kind: 'donut', rows: rows.slice(0, 6) }).some((s) => s.other)).toBe(false)
})

test('the table shows x and every series under readable headers, all rows', () => {
  const table = chartTable(byStatus)
  expect(table.columns).toEqual([{ key: 'status', label: 'Status' }, { key: 'count', label: 'Tasks' }])
  expect(table.rows).toEqual([['Todo', '4'], ['In progress', '2'], ['None', '']])
  expect(chartTable({ ...byStatus, x: 'due_week' }).columns[0].label).toBe('Due week')
})

test('a chart is named by its title, or by its series and x', () => {
  expect(chartLabel(byStatus)).toBe('Bar chart: Open tasks by status')
  expect(chartLabel({ ...byStatus, kind: 'line', title: null, series: [{ key: 'a', label: 'Opened' }, { key: 'b', label: 'Closed' }], x: 'week' })).toBe('Line chart: Opened and Closed by week')
})

test('axis numbers are compact', () => {
  expect(compactNumber(1500)).toBe('1.5K')
  expect(compactNumber(12)).toBe('12')
})

test('axis labels are short: a date reads as month and day, a long name ends in an ellipsis', () => {
  expect(axisLabel('2026-12-14')).toBe('Dec 14')
  expect(axisLabel('In progress')).toBe('In progres…')
  expect(axisLabel('Todo')).toBe('Todo')
})

test('a chart of whole numbers (counts) says so, so its axis shows no fractions', () => {
  const counts: ChartSpec = { kind: 'bar', x: 'status', series: [{ key: 'n', label: 'Tasks' }], rows: [{ status: 'Backlog', n: 1 }, { status: 'Todo', n: 0 }] }
  expect(wholeValues(counts)).toBe(true)
  expect(wholeValues({ ...counts, rows: [{ status: 'Backlog', n: 1.5 }] })).toBe(false)
})

test('ticks are round steps from zero past the largest value', () => {
  expect(niceTicks(0, 9)).toEqual([0, 2.5, 5, 7.5, 10])
  expect(niceTicks(0, 37)).toEqual([0, 10, 20, 30, 40])
  expect(niceTicks(0, 1500)).toEqual([0, 500, 1000, 1500])
  expect(niceTicks(-3, 7)).toEqual([-5, -2.5, 0, 2.5, 5, 7.5])
})

test('an empty or flat chart still has an axis', () => {
  expect(niceTicks(0, 0)).toEqual([0, 1])
})

test('whole-number ticks for counts: no 0.25 or 2.5 steps', () => {
  expect(niceTicks(0, 1, 4, true)).toEqual([0, 1])
  expect(niceTicks(0, 3, 4, true)).toEqual([0, 1, 2, 3])
  expect(niceTicks(0, 9, 4, true)).toEqual([0, 5, 10])
  expect(niceTicks(0, 37, 4, true)).toEqual([0, 10, 20, 30, 40])
})
