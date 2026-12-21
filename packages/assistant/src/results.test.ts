import { expect, test } from 'bun:test'
import { databaseTable, senderName } from './results'

test('the sender of a thread (a list of people) or of one message (one person, or none)', () => {
  expect(senderName([{ name: 'Ada', address: 'ada@example.com' }, { name: 'Grace' }])).toBe('Ada')
  expect(senderName({ name: '', address: 'grace@example.com' })).toBe('grace@example.com')
  expect(senderName(null)).toBe('')
  expect(senderName([])).toBe('')
})

test('a database row shows its title, then the properties of its values, not its metadata', () => {
  const table = databaseTable([
    {
      id: 'r1',
      title: 'Launch',
      url: 'https://orbit.test/r1',
      created_at: 1,
      created_by: { id: 'u1', name: 'Ada' },
      values: { Status: 'Doing', Owner: [{ id: 'u1', name: 'Ada' }], Due: { start: '2026-12-01', end: '2026-12-03' }, Related: [{ id: 'p1', title: 'Plan' }], Points: 3, Empty: null },
    },
    { id: 'r2', title: 'Retro', values: { Status: 'Done', Notes: 'Went well' } },
  ])
  expect(table.columns).toEqual(['Title', 'Status', 'Owner', 'Due', 'Related', 'Points'])
  expect(table.rows).toEqual([
    ['Launch', 'Doing', 'Ada', '2026-12-01 – 2026-12-03', 'Plan', '3'],
    ['Retro', 'Done', '', '', '', ''],
  ])
})
