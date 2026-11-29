import { expect, test } from 'bun:test'

import { FILE_SHARE_HREF, itemActions, itemHref, itemSubtitle, listHref, parseListKind, SHARE_HREF } from './browse'

const item = (fields: Partial<Parameters<typeof itemActions>[0]> = {}) => ({ id: 'i1', kind: 'file', status: 'ready', role: 'editor', ...fields })

test('items open their own screens', () => {
  expect(itemHref({ id: 'f1', kind: 'file' })).toBe('/drive/file/f1')
  expect(itemHref({ id: 'd1', kind: 'folder' })).toBe('/drive/folder/d1')
  expect(SHARE_HREF('f1')).toBe('/drive/share/f1')
  expect(FILE_SHARE_HREF('f1')).toBe('/drive/file/f1/share')
})

test('list kinds parse and build routes', () => {
  expect(parseListKind('recent')).toBe('recent')
  expect(parseListKind('trash')).toBe('trash')
  expect(parseListKind('nope')).toBeNull()
  expect(parseListKind(undefined)).toBeNull()
  expect(listHref('starred')).toBe('/drive/list/starred')
  expect(listHref('trash', 'd1')).toBe('/drive/list/trash?driveId=d1')
})

test('the row menu follows the status, the role and the trash', () => {
  expect(itemActions(item(), { inTrash: false })).toEqual(['open', 'share', 'rename', 'move', 'star', 'trash'])
  expect(itemActions(item({ role: 'viewer' }), { inTrash: false })).toEqual(['open', 'share', 'star'])
  expect(itemActions(item(), { inTrash: true })).toEqual(['restore', 'deleteForever'])
  expect(itemActions(item({ status: 'failed', role: 'viewer' }), { inTrash: false })).toEqual(['remove'])
  expect(itemActions(item({ status: 'processing' }), { inTrash: false })).toEqual([])
})

test('the subtitle is the date and the size of a file', () => {
  const when = '2026-11-20T10:00:00Z'
  expect(itemSubtitle({ kind: 'file', status: 'ready', byte_size: 1500, updated_at: when })).toMatch(/1\.5 KB$/)
  expect(itemSubtitle({ kind: 'folder', status: 'ready', byte_size: 0, updated_at: when })).not.toContain('KB')
  expect(itemSubtitle({ kind: 'file', status: 'processing', byte_size: 1500, updated_at: when })).toBe('Processing…')
  expect(itemSubtitle({ kind: 'file', status: 'failed', byte_size: 1500, updated_at: when })).toBe('Upload failed')
})
