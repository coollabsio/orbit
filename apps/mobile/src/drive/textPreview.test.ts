import { expect, test } from 'bun:test'

import { TEXT_PREVIEW_MAX } from './driveLib'
import { cutPreview, isTruncated, previewStatus, previewTotal, TEXT_PREVIEW_RANGE } from './textPreview'

test('the range asks for the first 2 MB', () => {
  expect(TEXT_PREVIEW_RANGE).toBe('bytes=0-1999999')
})

test('the total comes from Content-Range, else the item size', () => {
  expect(previewTotal('bytes 0-1999999/5000000', 1)).toBe(5_000_000)
  expect(previewTotal(null, 42)).toBe(42)
  expect(previewTotal('garbage', 7)).toBe(7)
  expect(isTruncated(TEXT_PREVIEW_MAX)).toBe(false)
  expect(isTruncated(TEXT_PREVIEW_MAX + 1)).toBe(true)
})

test('a cut preview loses its partial last line, an uncut one is whole', () => {
  expect(cutPreview('one\ntwo\npart', true)).toBe('one\ntwo')
  expect(cutPreview('one\ntwo\n', false)).toBe('one\ntwo\n')
})

test('a cut file without a line break keeps its text and loses only a broken last character', () => {
  expect(cutPreview('abcdef', true)).toBe('abcdef')
  expect(cutPreview('abc�', true)).toBe('abc')
  expect(cutPreview('', true)).toBe('')
})

test('200 and 206 carry text, 416 is an empty file', () => {
  expect(previewStatus(200)).toBe('ok')
  expect(previewStatus(206)).toBe('ok')
  expect(previewStatus(416)).toBe('empty')
  expect(previewStatus(404)).toBe('failed')
})
