import { expect, test } from 'bun:test'
import { pageFileId } from './pageFileActions'

test('reads the file id of a page file URL and nothing else', () => {
  expect(pageFileId('/api/v1/workspaces/w1/pages/p1/files/f9')).toBe('f9')
  expect(pageFileId('/api/v1/workspaces/w1/pages/p1/files/f9?inline=1')).toBe('f9')
  expect(pageFileId('https://example.com/a.pdf')).toBeNull()
})
