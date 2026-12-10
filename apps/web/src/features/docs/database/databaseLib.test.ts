import { describe, expect, test } from 'bun:test'
import { neighborRows } from './databaseLib'

describe('neighborRows', () => {
  const order = ['r3', 'r1', 'r4']

  test('previous and next follow the view order', () => {
    expect(neighborRows(order, 'r3')).toEqual({ previous: null, next: 'r1' })
    expect(neighborRows(order, 'r1')).toEqual({ previous: 'r3', next: 'r4' })
    expect(neighborRows(order, 'r4')).toEqual({ previous: 'r1', next: null })
  })

  test('a row the view does not show has no neighbors', () => {
    expect(neighborRows(order, 'r2')).toEqual({ previous: null, next: null })
  })
})
