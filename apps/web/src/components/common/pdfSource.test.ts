import { afterEach, expect, test } from 'bun:test'
import { PDFDataRangeTransport } from 'pdfjs-dist'
import { FIRST_BYTES, openPdf, PDF_PREVIEW_LIMIT, RANGE_BYTES, totalBytes } from './pdfSource'

const originalFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = originalFetch
})

const signal = new AbortController().signal
const settle = () => new Promise((resolve) => setTimeout(resolve, 20))

interface Sent {
  range: string | null
  ifRange: string | null
  authorization: string | null
  redirect: string | undefined
  credentials: string | undefined
}

/** A server of one file. `answer` can replace the response of a request. */
function serve(size: number, { ranges = true, answer }: { ranges?: boolean; answer?: (index: number) => Response | null } = {}) {
  const sent: Sent[] = []
  globalThis.fetch = (async (_url: string, init: RequestInit) => {
    const headers = new Headers(init.headers)
    sent.push({ range: headers.get('range'), ifRange: headers.get('if-range'), authorization: headers.get('authorization'), redirect: init.redirect, credentials: init.credentials })
    const replaced = answer?.(sent.length - 1)
    if (replaced) return replaced
    const [, from, to] = /bytes=(\d+)-(\d+)/.exec(headers.get('range') ?? '')!
    if (!ranges) return new Response(new Uint8Array(size), { headers: { 'content-length': String(size) } })
    const end = Math.min(Number(to), size - 1)
    return new Response(new Uint8Array(end - Number(from) + 1).fill(Number(from) % 251), { status: 206, headers: { 'content-range': `bytes ${from}-${end}/${size}`, etag: '"v1"' } })
  }) as unknown as typeof fetch
  return sent
}

test('reads the total of a Content-Range', () => {
  expect(totalBytes('bytes 0-99/1234')).toBe(1234)
  expect(totalBytes('bytes 0-99/*')).toBeNull()
  expect(totalBytes(null)).toBeNull()
})

test('a file the server sends whole, or a short one, comes in one piece', async () => {
  serve(5_000_000, { ranges: false })
  expect(await openPdf('/a', { signal, onFailed() {} })).toMatchObject({ data: { byteLength: 5_000_000 } })
  const sent = serve(1000)
  expect(await openPdf('/a', { signal, onFailed() {} })).toMatchObject({ data: { byteLength: 1000 } })
  expect(sent).toHaveLength(1)
})

test('a large file is read in ranges of one version, with the token and without cookies or redirects', async () => {
  const sent = serve(50_000_000)
  const source = await openPdf('/a', { token: 't', signal, onFailed() {} })
  if (!('range' in source)) throw new Error('expected ranges')
  expect(source.range).toBeInstanceOf(PDFDataRangeTransport)
  expect(source.range.length).toBe(50_000_000)
  expect(source).toMatchObject({ rangeChunkSize: RANGE_BYTES, disableAutoFetch: true, disableStream: true })
  const got: { begin: number; length: number }[] = []
  source.range.onDataRange = (begin: number, chunk: Uint8Array) => void got.push({ begin, length: chunk.byteLength })
  source.range.requestDataRange(FIRST_BYTES, FIRST_BYTES + RANGE_BYTES)
  await settle()
  expect(got).toEqual([{ begin: FIRST_BYTES, length: RANGE_BYTES }])
  expect(sent.map((request) => request.range)).toEqual([`bytes=0-${FIRST_BYTES - 1}`, `bytes=${FIRST_BYTES}-${FIRST_BYTES + RANGE_BYTES - 1}`])
  expect(sent[1]!.ifRange).toBe('"v1"')
  for (const request of sent) expect(request).toMatchObject({ authorization: 'Bearer t', credentials: 'omit', redirect: 'error' })
})

test('a file that is too large is refused before its bytes are read', async () => {
  serve(PDF_PREVIEW_LIMIT + 1)
  await expect(openPdf('/a', { signal, onFailed() {} })).rejects.toThrow('too large')
  serve(0, { answer: () => new Response('x', { headers: { 'content-length': String(PDF_PREVIEW_LIMIT + 1) } }) })
  await expect(openPdf('/a', { signal, onFailed() {} })).rejects.toThrow('too large')
})

test('a failed range is tried again; a replaced file fails once', async () => {
  let failed = 0
  let got = 0
  serve(50_000_000, { answer: (index) => (index === 1 ? new Response('', { status: 503 }) : null) })
  const first = await openPdf('/a', { signal, onFailed: () => (failed += 1), retryDelays: [0] })
  if (!('range' in first)) throw new Error('expected ranges')
  first.range.onDataRange = () => void (got += 1)
  first.range.requestDataRange(FIRST_BYTES, FIRST_BYTES + RANGE_BYTES)
  await settle()
  expect([got, failed]).toEqual([1, 0])

  serve(50_000_000, { answer: (index) => (index > 0 ? new Response('new bytes') : null) })
  const second = await openPdf('/a', { signal, onFailed: () => (failed += 1), retryDelays: [0] })
  if (!('range' in second)) throw new Error('expected ranges')
  second.range.onDataRange = () => void (got += 1)
  second.range.requestDataRange(FIRST_BYTES, FIRST_BYTES + RANGE_BYTES)
  second.range.requestDataRange(FIRST_BYTES + RANGE_BYTES, FIRST_BYTES + 2 * RANGE_BYTES)
  await settle()
  expect([got, failed]).toEqual([1, 1])
})
