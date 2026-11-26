import { expect, test } from 'bun:test'

import { allowPdfEmbedRequest, pdfEmbedMessage, pdfEmbedUri } from './pdfEmbed'

test('the PDF message holds a same-origin download path and the token, never in a URL', () => {
  const message = JSON.parse(pdfEmbedMessage('w1', 'i1', 'tok')) as { url: string; token: string }
  expect(message.url).toBe('/api/v1/workspaces/w1/drive/items/i1/download')
  expect(message.token).toBe('tok')
  expect(message.url).not.toContain('tok')
  expect(message.url).not.toContain('?')
  expect(pdfEmbedUri('https://orbit.test/')).toBe('https://orbit.test/pdf-embed.html')
  expect(pdfEmbedUri('https://orbit.test/')).not.toContain('tok')
})

test('the WebView may load only the embed page', () => {
  const server = 'https://orbit.test'
  expect(allowPdfEmbedRequest('https://orbit.test/pdf-embed.html', server)).toBe(true)
  expect(allowPdfEmbedRequest('about:blank', server)).toBe(false)
  expect(allowPdfEmbedRequest('https://orbit.test/pdf-embed.html?x=1', server)).toBe(true)
  expect(allowPdfEmbedRequest('http://orbit.test/pdf-embed.html', server)).toBe(false)
  expect(allowPdfEmbedRequest('', server)).toBe(false)
  expect(allowPdfEmbedRequest('https://evil.test/pdf-embed.html', server)).toBe(false)
  expect(allowPdfEmbedRequest('https://orbit.test/other', server)).toBe(false)
  expect(allowPdfEmbedRequest('not a url', server)).toBe(false)
})
