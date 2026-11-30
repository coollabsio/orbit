import { expect, test } from 'bun:test'

import { canEditRole, downloadPath, formatBytes, TEXT_PREVIEW_MAX, viewerKind } from './driveLib'

// The same table as the web's `features/drive/driveLib.test.ts`: both apps must pick the same viewer.
test('viewerKind matches web', () => {
  expect(viewerKind('image/png', 'a.png')).toBe('image')
  expect(viewerKind('image/svg+xml', 'logo.svg')).toBe('none')
  expect(viewerKind('video/mp4', 'a.mp4')).toBe('video')
  expect(viewerKind('audio/mpeg', 'a.mp3')).toBe('audio')
  expect(viewerKind('application/pdf', 'a.pdf')).toBe('pdf')
  expect(viewerKind('text/markdown', 'a.txt')).toBe('markdown')
  expect(viewerKind('application/octet-stream', 'README.md')).toBe('markdown')
  expect(viewerKind('application/json', 'a.json')).toBe('text')
  expect(viewerKind('text/plain', 'a')).toBe('text')
  expect(viewerKind('text/html', 'a.html')).toBe('none')
  expect(viewerKind(null, 'main.rs')).toBe('text')
  expect(viewerKind(null, 'photo.JPG')).toBe('image')
  expect(viewerKind(null, 'blob')).toBe('none')
  expect(viewerKind('application/zip', 'a.zip')).toBe('none')
})

test('the text cap is 2 MB, sizes are decimal, and only editors edit', () => {
  expect(TEXT_PREVIEW_MAX).toBe(2_000_000)
  expect(formatBytes(999)).toBe('999 B')
  expect(formatBytes(1_500_000)).toBe('1.5 MB')
  expect(formatBytes(5_000_000_000)).toBe('5 GB')
  expect(canEditRole('editor')).toBe(true)
  expect(canEditRole('viewer')).toBe(false)
  expect(downloadPath('w1', { id: 'i1', kind: 'folder' })).toBe('/api/v1/workspaces/w1/drive/items/i1/zip')
})
