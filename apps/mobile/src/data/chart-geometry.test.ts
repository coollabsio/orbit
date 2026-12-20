import { expect, test } from 'bun:test'

import { arcPath, barPath, labelIndexes, linePath, niceTicks } from './chart-geometry'

test('ticks are round steps from zero past the largest value', () => {
  expect(niceTicks(0, 9)).toEqual([0, 2.5, 5, 7.5, 10])
  expect(niceTicks(0, 37)).toEqual([0, 10, 20, 30, 40])
  expect(niceTicks(0, 1500)).toEqual([0, 500, 1000, 1500])
  expect(niceTicks(-3, 7)).toEqual([-5, -2.5, 0, 2.5, 5, 7.5])
})

test('an empty or flat chart still has an axis', () => {
  expect(niceTicks(0, 0)).toEqual([0, 1])
})

test('a bar is anchored to the baseline and rounds only its data end', () => {
  // up from the baseline at y=100 to y=60: the top corners are rounded
  expect(barPath(10, 100, 60, 20, 4)).toBe('M10 100 V64 Q10 60 14 60 H26 Q30 60 30 64 V100 Z')
  // down from the baseline: the bottom corners are rounded
  expect(barPath(10, 50, 90, 20, 4)).toBe('M10 50 V86 Q10 90 14 90 H26 Q30 90 30 86 V50 Z')
  // a bar shorter than its radius keeps a smaller radius
  expect(barPath(0, 100, 98, 10, 4)).toBe('M0 100 V100 Q0 98 2 98 H8 Q10 98 10 100 V100 Z')
})

test('a line runs through its points', () => {
  expect(linePath([[0, 10], [5, 20], [10, 0]])).toBe('M0 10 L5 20 L10 0')
})

test('a ring slice goes out along the outer arc and back along the inner one', () => {
  const quarter = arcPath(50, 50, 20, 40, 0, Math.PI / 2)
  expect(quarter).toBe('M50 10 A40 40 0 0 1 90 50 L70 50 A20 20 0 0 0 50 30 Z')
  // a whole ring is drawn as two halves: one arc cannot start and end at the same point
  expect(arcPath(50, 50, 20, 40, 0, Math.PI * 2).match(/A40/g)).toHaveLength(2)
})

test('long axes label every few points, always the first and the last', () => {
  expect(labelIndexes(4, 6)).toEqual([0, 1, 2, 3])
  expect(labelIndexes(12, 5)).toEqual([0, 3, 6, 9, 11])
})

test('whole-number ticks for counts: no 0.25 or 2.5 steps', () => {
  expect(niceTicks(0, 1, 4, true)).toEqual([0, 1])
  expect(niceTicks(0, 3, 4, true)).toEqual([0, 1, 2, 3])
  expect(niceTicks(0, 9, 4, true)).toEqual([0, 5, 10])
  expect(niceTicks(0, 37, 4, true)).toEqual([0, 10, 20, 30, 40])
})
