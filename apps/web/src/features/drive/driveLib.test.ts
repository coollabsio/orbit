import { expect, test } from 'bun:test'
import { fileIcon, TEXT_PREVIEW_MAX, viewerKind } from './driveLib'

test('viewerKind maps types', () => {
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

test('every kind has an icon and the text cap is 2 MB', () => {
  for (const kind of ['image', 'video', 'audio', 'pdf', 'text', 'markdown', 'none'] as const) expect(fileIcon(kind)).toBeTruthy()
  expect(TEXT_PREVIEW_MAX).toBe(2_000_000)
})
