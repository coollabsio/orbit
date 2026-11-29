import { expect, test } from 'bun:test'

import { ApiProblem } from '@orbit/api/problem'
import type { Drive, DriveItem } from '@orbit/api/generated/types.gen'

import { driveLabel, FILE_SHARE_HREF, itemActions, itemHref, itemSubtitle, listHref, loadFailed, ownerName, parseListKind, SHARE_HREF } from './browse'
import { openList, rememberList } from './openList'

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

test('a refetch that fails keeps the data, and an item that is gone does not', () => {
  const problem = (status: number) => new ApiProblem({ status, detail: 'x' } as ConstructorParameters<typeof ApiProblem>[0])
  expect(loadFailed({ data: {}, isError: false, error: null })).toBe(false)
  expect(loadFailed({ data: {}, isError: true, error: new Error('offline') })).toBe(false)
  expect(loadFailed({ data: {}, isError: true, error: problem(503) })).toBe(false)
  expect(loadFailed({ data: {}, isError: true, error: problem(404) })).toBe(true)
  expect(loadFailed({ data: undefined, isError: true, error: new Error('offline') })).toBe(true)
})

test('the owner and the drive of an item, in and outside the caller’s drives', () => {
  const drives = [
    { id: 'p', kind: 'personal', name: null, owner_user_id: 'u1' },
    { id: 's', kind: 'shared', name: 'Team', owner_user_id: null },
  ] as Drive[]
  const members = [{ user_id: 'u1', display_name: 'One' }, { user_id: 'u2', display_name: 'Two' }]
  expect(['p', 's', 'other'].map((id) => driveLabel(drives, id))).toEqual(['My Drive', 'Team', 'Shared with me'])
  expect(driveLabel(undefined, 'p')).toBe('Drive')
  expect(['p', 's', 'other'].map((id) => ownerName(drives, members, { drive_id: id, created_by: 'u2' }))).toEqual(['One', 'Team', 'Two'])
})

test('the viewer walks the ready files of the last opened list', () => {
  const file = (id: string, over: Partial<DriveItem> = {}) => ({ id, kind: 'file', status: 'ready', ...over }) as DriveItem
  rememberList([file('b'), file('f', { kind: 'folder' }), file('busy', { status: 'processing' }), file('a')])
  expect(openList('a')?.map((row) => row.id)).toEqual(['b', 'a'])
  expect(openList('elsewhere')).toBeNull()
})
