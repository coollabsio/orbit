/**
 * The mobile side of the PDF embed page (`apps/web/src/pdfEmbed.tsx`): a WebView loads `${server}/pdf-embed.html` and the
 * app posts ONE message `{url, token}`. The token travels in the message only, never in a URL.
 */
import { downloadPath } from './driveLib'

export const PDF_EMBED_PATH = '/pdf-embed.html'

/** The page the WebView loads. */
export const pdfEmbedUri = (server: string) => `${server.replace(/\/+$/, '')}${PDF_EMBED_PATH}`

/** The string for `webViewRef.postMessage`: a same-origin download path (no query) and the bearer token. */
export const pdfEmbedMessage = (workspaceId: string, itemId: string, token: string): string =>
  JSON.stringify({ url: downloadPath(workspaceId, { id: itemId, kind: 'file' }), token })

/**
 * The WebView's `originWhitelist`: the bare origin. The library matches it against the origin of a page, without a path,
 * so `${origin}/*` matches nothing (iOS then opens the page in Safari). `allowPdfEmbedRequest` is the exact check.
 */
export const pdfEmbedWhitelist = (server: string): string[] => [new URL(server).origin]

/** The WebView may load only the embed page (the page makes its own fetches; the WebView itself never navigates away). Also the test for "the page showing now is the embed page", before the token is posted. */
export function allowPdfEmbedRequest(requestUrl: string, server: string): boolean {
  try {
    const wanted = new URL(pdfEmbedUri(server))
    const asked = new URL(requestUrl)
    return asked.origin === wanted.origin && asked.pathname === wanted.pathname
  } catch {
    return false
  }
}
