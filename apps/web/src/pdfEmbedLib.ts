/** The Drive download path a PDF may be fetched from (the session API and the public API). */
const DOWNLOAD_PATH = /^\/api\/(?:public\/)?v1\/workspaces\/[A-Za-z0-9_-]+\/drive\/items\/[A-Za-z0-9_-]+\/download$/

export type PdfEmbedRequest = { url: string; token: string }

/**
 * Reads one `message` payload of the PDF embed page (a JSON string or an object). Returns the request only when `url`
 * is a Drive download link on the page's own origin (no credentials in it, no query, no fragment) and `token` is a
 * non-empty string. Everything else is `null`: the page ignores the message and keeps showing nothing.
 */
export function parsePdfEmbedMessage(data: unknown, origin: string): PdfEmbedRequest | null {
  let value: unknown = data
  if (typeof data === 'string') {
    try {
      value = JSON.parse(data)
    } catch {
      return null
    }
  }
  if (typeof value !== 'object' || value === null) return null
  const { url, token } = value as Record<string, unknown>
  if (typeof url !== 'string' || typeof token !== 'string' || token === '' || token.length > 4096) return null
  let parsed: URL
  try {
    parsed = new URL(url, origin)
  } catch {
    return null
  }
  if (parsed.origin !== origin || parsed.username || parsed.password || parsed.search || parsed.hash) return null
  if (!DOWNLOAD_PATH.test(parsed.pathname)) return null
  return { url: parsed.pathname, token }
}
