import { expect, test } from 'bun:test'
import { parsePdfEmbedMessage } from './pdfEmbedLib'

const origin = 'https://orbit.example'
const path = '/api/v1/workspaces/w1/drive/items/i1/download'

test('a download link of this origin with a token is accepted, as JSON or as an object', () => {
  expect(parsePdfEmbedMessage(JSON.stringify({ url: path, token: 't' }), origin)).toEqual({ url: path, token: 't' })
  expect(parsePdfEmbedMessage({ url: `${origin}${path}`, token: 't' }, origin)).toEqual({ url: path, token: 't' })
  expect(parsePdfEmbedMessage({ url: '/api/public/v1/workspaces/w1/drive/items/i1/download', token: 't' }, origin)).not.toBeNull()
})

test('another origin, another path, extras and bad payloads are ignored', () => {
  const bad: unknown[] = [
    { url: `https://evil.example${path}`, token: 't' },
    { url: `//evil.example${path}`, token: 't' },
    { url: `https://user:pw@orbit.example${path}`, token: 't' },
    { url: '/api/v1/workspaces/w1/drive/items/i1/zip', token: 't' },
    { url: '/api/v1/workspaces/w1/drive/items/i1/download/../zip', token: 't' },
    { url: `${path}?x=1`, token: 't' },
    { url: `${path}#x`, token: 't' },
    { url: 'javascript:alert(1)', token: 't' },
    { url: path },
    { url: path, token: '' },
    { url: path, token: 5 },
    'not json',
    null,
    42,
  ]
  for (const message of bad) expect(parsePdfEmbedMessage(message, origin)).toBeNull()
})
