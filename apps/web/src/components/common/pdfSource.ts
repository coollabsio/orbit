// How the PDF viewer reads a file: in ranges when the server takes `Range` (Drive files), so a large PDF is not held in
// memory as a whole; otherwise in one piece. It fetches by itself, not through pdf.js, to keep the token rules: no
// cookies and no redirects when a Bearer token is sent.
import { PDFDataRangeTransport } from 'pdfjs-dist'

/** What one request of a range asks for; the first request of a file asks for `FIRST_BYTES`. */
export const RANGE_BYTES = 256 * 1024
export const FIRST_BYTES = 4 * RANGE_BYTES
/** A larger PDF is not shown: pdf.js reserves memory for the whole file, whatever the range it reads. */
export const PDF_PREVIEW_LIMIT = 256 * 1024 * 1024
const RETRY_DELAYS = [500, 2000]

export type PdfSource = { data: Uint8Array } | { range: PDFDataRangeTransport; rangeChunkSize: number; disableAutoFetch: true; disableStream: true }

/** The total of a `Content-Range: bytes 0-99/1234`. */
export function totalBytes(contentRange: string | null): number | null {
  const total = /^bytes \d+-\d+\/(\d+)$/.exec(contentRange ?? '')?.[1]
  return total ? Number(total) : null
}

/**
 * Opens the PDF at `url`. `onFailed` is called once when a later range cannot be read: then the pages that wait for it
 * never draw. Throws when the file cannot be fetched or is larger than `PDF_PREVIEW_LIMIT`.
 */
export async function openPdf(url: string, { token, signal, onFailed, retryDelays = RETRY_DELAYS }: { token?: string; signal: AbortSignal; onFailed: () => void; retryDelays?: number[] }): Promise<PdfSource> {
  const read = (headers: Record<string, string>) =>
    fetch(url, { signal, ...(token ? { credentials: 'omit' as const, redirect: 'error' as const, headers: { ...headers, Authorization: `Bearer ${token}` } } : { credentials: 'same-origin' as const, headers }) })

  const first = await read({ Range: `bytes=0-${FIRST_BYTES - 1}` })
  const total = first.status === 206 ? totalBytes(first.headers.get('content-range')) : Number(first.headers.get('content-length') ?? 0)
  if (!first.ok || total === null || total > PDF_PREVIEW_LIMIT) {
    void first.body?.cancel()
    throw new Error(first.ok ? 'This PDF is too large to show' : `HTTP ${first.status}`)
  }
  const data = new Uint8Array(await first.arrayBuffer())
  if (first.status !== 206 || data.byteLength >= total) return { data }

  // A file that is replaced meanwhile answers 200 with the new bytes, which must not mix with the old ones.
  const etag = first.headers.get('etag')
  const readRange = async (begin: number, end: number) => {
    for (let attempt = 0; ; attempt += 1) {
      try {
        const response = await read({ Range: `bytes=${begin}-${end - 1}`, ...(etag ? { 'If-Range': etag } : {}) })
        if (response.status !== 206) {
          void response.body?.cancel()
          throw new Error(`HTTP ${response.status}`)
        }
        return new Uint8Array(await response.arrayBuffer())
      } catch (error) {
        const delay = retryDelays[attempt]
        if (signal.aborted || delay === undefined) throw error
        await new Promise((resolve) => setTimeout(resolve, delay))
      }
    }
  }

  let closed = false
  class Ranges extends PDFDataRangeTransport {
    requestDataRange(begin: number, end: number) {
      readRange(begin, end).then(
        (chunk) => {
          if (!closed && !signal.aborted) this.onDataRange(begin, chunk)
        },
        () => {
          if (closed || signal.aborted) return
          closed = true
          onFailed()
        },
      )
    }
    abort() {
      closed = true
    }
  }
  return { range: new Ranges(total, data), rangeChunkSize: RANGE_BYTES, disableAutoFetch: true, disableStream: true }
}
