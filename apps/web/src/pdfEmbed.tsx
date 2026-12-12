/**
 * PDF embed page: `/pdf-embed.html`, a second Vite entry that the mobile app loads in a `react-native-webview`
 * WebView to show a Drive PDF with pdf.js (the same pages as the web viewer). It has no app shell and shows nothing
 * until it gets a valid message, so it is harmless in a normal browser tab.
 *
 * Message contract (mobile Task 27). The WebView loads `https://<server origin>/pdf-embed.html` and the app then sends
 * ONE message with `webViewRef.current.postMessage(JSON.stringify({ url, token }))`:
 *   - `url`: the Drive download link of the file, a path on the server origin: `/api/v1/workspaces/{workspaceId}/drive/items/{itemId}/download`
 *     (or `/api/public/v1/...`). An absolute URL is fine when its origin is the page's own. No query, fragment or credentials.
 *   - `token`: the API token (sent as `Authorization: Bearer <token>`). The WebView has no session cookie.
 * Send it from `onLoadEnd` (or later); the page listens from the start, on `window` (iOS) and on `document` (Android),
 * where react-native-webview delivers `postMessage`. A later valid message replaces the document; an invalid one is ignored.
 * The page replies with nothing. Set `originWhitelist` to the server origin and `javaScriptEnabled`.
 *
 * Rules the page enforces: a `url` of another origin or another path is ignored (the token never goes anywhere else);
 * the token is held in memory only (no storage) and is never logged.
 */
import { StrictMode, useEffect, useState } from 'react'
import { createRoot } from 'react-dom/client'
import './index.css'
import { PdfDocumentBody } from '@/components/common/PdfViewer'
import { parsePdfEmbedMessage, type PdfEmbedRequest } from './pdfEmbedLib'

function PdfEmbed() {
  const [request, setRequest] = useState<PdfEmbedRequest | null>(null)
  useEffect(() => {
    const onMessage = (event: Event) => {
      const next = parsePdfEmbedMessage((event as MessageEvent).data, window.location.origin)
      if (next) setRequest(next)
    }
    window.addEventListener('message', onMessage)
    document.addEventListener('message', onMessage)
    return () => {
      window.removeEventListener('message', onMessage)
      document.removeEventListener('message', onMessage)
    }
  }, [])
  if (!request) return null
  return (
    <div className="flex h-svh flex-col bg-neutral-900 text-white">
      <PdfDocumentBody url={request.url} token={request.token} failed={<p className="m-auto text-center text-sm text-white/80">This PDF cannot be shown.</p>} />
    </div>
  )
}

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <PdfEmbed />
  </StrictMode>,
)
