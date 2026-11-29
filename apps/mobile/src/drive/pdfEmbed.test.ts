import { expect, test } from 'bun:test'

import { allowPdfEmbedRequest, pdfEmbedMessage, pdfEmbedUri, pdfEmbedWhitelist } from './pdfEmbed'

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

/** The rule of react-native-webview (`src/WebViewShared.tsx`): the origin of the page against an anchored pattern. */
function passesWhitelist(whitelist: string[], url: string): boolean {
  const origin = /^[A-Za-z][A-Za-z0-9+\-.]+:(\/\/)?[^/]*/.exec(url)?.[0] ?? ''
  const pattern = (entry: string) => `^${entry.replace(/[|\\{}()[\]^$+*?.]/g, '\\$&').replace(/-/g, '\\x2d').replace(/\\\*/g, '.*')}`
  return whitelist.some((entry) => new RegExp(pattern(entry)).test(origin))
}

test('the WebView whitelist lets the embed page load in the app', () => {
  for (const server of ['https://orbit.test', 'https://orbit.test/', 'http://10.0.0.1:18888']) {
    expect(passesWhitelist(pdfEmbedWhitelist(server), pdfEmbedUri(server))).toBe(true)
    expect(passesWhitelist(pdfEmbedWhitelist(server), 'https://evil.test/pdf-embed.html')).toBe(false)
  }
  // what the library does with a path
  expect(passesWhitelist(['https://orbit.test/*'], 'https://orbit.test/pdf-embed.html')).toBe(false)
})
