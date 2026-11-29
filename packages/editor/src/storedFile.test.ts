import { expect, test } from 'bun:test'
import { storedFile } from './storedFile'

const W = '11111111-1111-1111-1111-111111111111'
const P = '22222222-2222-2222-2222-222222222222'
const F = '33333333-3333-3333-3333-333333333333'
const C = '44444444-4444-4444-4444-444444444444'
const page = `/api/v1/workspaces/${W}/pages/${P}/files/${F}`

test('reads page files and task attachments from their download paths', () => {
  expect(storedFile(page)).toEqual({ kind: 'page_file', workspaceId: W, id: F })
  expect(storedFile(`/api/v1/workspaces/${W}/tasks/${P}/attachments/${F}/download`)).toEqual({ kind: 'task_attachment', workspaceId: W, id: F })
  expect(storedFile(`/api/v1/workspaces/${W}/tasks/${P}/comments/${C}/attachments/${F}/download`)).toEqual({ kind: 'task_attachment', workspaceId: W, id: F })
})

test('no other URL is a stored file', () => {
  for (const url of ['', 'blob:x', 'https://example.com/a.pdf', `https://example.com${page}`, `//example.com${page}`, `https://example.com/?x=${page}`, `${page}?inline=1`, `${page}/x`, `/api/v1/workspaces/${W}/pages/p1/files/f9`]) expect(storedFile(url)).toBeNull()
})
