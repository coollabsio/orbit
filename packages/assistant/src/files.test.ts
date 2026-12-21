import { expect, test } from 'bun:test'
import { fileRefusal, fileSize, isImage, messageFiles, maxMessageFiles, outgoingMessage } from './files'

test('the assistant reads images, PDFs and text files, and refuses others', () => {
  expect(fileRefusal({ name: 'shot.png', type: 'image/png' }, 0)).toBeNull()
  expect(fileRefusal({ name: 'spec.pdf', type: 'application/pdf' }, 0)).toBeNull()
  expect(fileRefusal({ name: 'notes.md', type: '' }, 0)).toBeNull()
  expect(fileRefusal({ name: 'export.csv', type: 'text/csv' }, 0)).toBeNull()
  expect(fileRefusal({ name: 'data.json', type: 'application/json' }, 0)).toBeNull()
  expect(fileRefusal({ name: 'movie.mp4', type: 'video/mp4' }, 0)).toBe('The assistant reads images, PDFs and text files.')
  expect(fileRefusal({ name: 'icon.svg', type: 'image/svg+xml' }, 0)).toBe('The assistant reads images, PDFs and text files.')
})

test(`a message holds at most ${maxMessageFiles} files`, () => {
  expect(fileRefusal({ name: 'a.txt', type: 'text/plain' }, 4)).toBeNull()
  expect(fileRefusal({ name: 'a.txt', type: 'text/plain' }, 5)).toBe('A message holds at most 5 files.')
})

test('sizes read in bytes, KB and MB', () => {
  expect(fileSize(900)).toBe('900 B')
  expect(fileSize(12_400)).toBe('12 KB')
  expect(fileSize(1_450_000)).toBe('1.4 MB')
})

test('the files of a message, in order, with an image flag', () => {
  const message = {
    parts: [
      { type: 'file', mediaType: 'image/png', url: '/f/1', filename: 'shot.png' },
      { type: 'text', text: 'Look' },
      { type: 'file', mediaType: 'text/markdown', url: '/f/2' },
    ],
  }
  expect(messageFiles(message)).toEqual([
    { url: '/f/1', mediaType: 'image/png', name: 'shot.png' },
    { url: '/f/2', mediaType: 'text/markdown', name: 'File' },
  ])
  expect(isImage('image/webp')).toBe(true)
  expect(isImage('application/pdf')).toBe(false)
})

test('a message of files only goes out without a text part', () => {
  const files = [{ type: 'file' as const, mediaType: 'image/png', url: '/f/1', filename: 'a.png' }]
  expect(outgoingMessage('Look', files)).toEqual({ text: 'Look', files })
  expect(outgoingMessage('', files)).toEqual({ files })
  expect(outgoingMessage('Hi', [])).toEqual({ text: 'Hi', files: [] })
})

test('a text file the picker offers is taken whatever type the picker reports; the server checks the bytes', () => {
  expect(fileRefusal({ name: 'config.yaml', type: 'application/yaml' }, 0)).toBeNull()
  expect(fileRefusal({ name: 'notes.MD', type: 'application/x-markdown' }, 0)).toBeNull()
  expect(fileRefusal({ name: 'app.log', type: 'application/x-log' }, 0)).toBeNull()
  expect(fileRefusal({ name: 'setup.exe', type: 'application/x-msdownload' }, 0)).toBe('The assistant reads images, PDFs and text files.')
})
