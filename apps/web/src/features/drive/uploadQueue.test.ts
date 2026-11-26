import { afterEach, beforeEach, expect, mock, test } from 'bun:test'

interface Options {
  metadata: Record<string, string>
  headers: Record<string, string>
  onProgress: (sent: number, total: number) => void
  onSuccess: () => void
  onError: (error: Error) => void
  onAfterResponse: (req: unknown, res: { getHeader: (name: string) => string | undefined }) => void
  onShouldRetry: (error: unknown) => boolean
  retryDelays: number[]
  chunkSize: number
}

const started: FakeUpload[] = []
const log: string[] = []

class FakeUpload {
  aborted = false
  constructor(
    public file: File,
    public options: Options,
  ) {}
  findPreviousUploads() {
    return Promise.resolve([])
  }
  resumeFromPreviousUpload() {}
  start() {
    log.push(`upload:${this.file.name}`)
    started.push(this)
  }
  abort() {
    this.aborted = true
    return Promise.resolve()
  }
}
mock.module('tus-js-client', () => ({ Upload: FakeUpload }))

const { enqueue: rawEnqueue, cancel, retry, getUploads, resetUploads, deps, MAX_PARALLEL } = await import('./uploadQueue')
const { uploadErrorMessage } = await import('./api/uploads')

const flush = () => new Promise((resolve) => setTimeout(resolve, 0))
const enqueue = async (...args: Parameters<typeof rawEnqueue>) => {
  await rawEnqueue(...args)
  await flush()
}

const originalFetch = globalThis.fetch
const originalDeps = { ...deps }
beforeEach(() => {
  started.length = 0
  log.length = 0
  resetUploads()
  deps.itemStatus = async () => 'processing'
})
afterEach(() => {
  globalThis.fetch = originalFetch
  Object.assign(deps, originalDeps)
  resetUploads()
})

const file = (name: string, relative?: string) => {
  const result = new File(['x'], name, { type: 'text/plain' })
  if (relative) Object.defineProperty(result, 'webkitRelativePath', { value: relative })
  return result
}
const target = { driveId: 'd1', parentId: null }
const failure = (status: number, body: unknown) =>
  Object.assign(new Error('tus failed'), { originalResponse: { getStatus: () => status, getBody: () => JSON.stringify(body) } })

test('runs at most three uploads at once', async () => {
  await enqueue('w1', target, ['a', 'b', 'c', 'd', 'e'].map((name) => file(name)))
  expect(MAX_PARALLEL).toBe(3)
  expect(started).toHaveLength(3)
  expect(getUploads().map((entry) => entry.state)).toEqual(['uploading', 'uploading', 'uploading', 'queued', 'queued'])
  started[0]!.options.onSuccess()
  await flush()
  expect(started).toHaveLength(4)
  expect(started[0]!.options.metadata).toEqual({ drive_id: 'd1', parent_id: '', name: 'a', type: 'text/plain' })
  expect(started[0]!.options.headers['X-Orbit-Contract']).toBeTruthy()
  expect(started[0]!.options.chunkSize).toBe(32 * 1024 * 1024)
})

test('folder upload creates folders before files', async () => {
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const request = input as Request
    const body = (await request.json()) as { name: string; parent_id: string | null }
    log.push(`folder:${body.parent_id ?? 'root'}/${body.name}`)
    return Response.json({ id: `id-${body.name}`, kind: 'folder', name: body.name })
  }) as unknown as typeof fetch
  await enqueue('w1', target, [file('one.txt', 'pics/one.txt'), file('two.txt', 'pics/sub/two.txt')])
  expect(log).toEqual(['folder:root/pics', 'folder:id-pics/sub', 'upload:one.txt', 'upload:two.txt'])
  expect(started[1]!.options.metadata.parent_id).toBe('id-sub')
})

test('failed upload can be retried', async () => {
  await enqueue('w1', target, [file('a')])
  started[0]!.options.onError(failure(500, { detail: 'Boom' }))
  expect(getUploads()[0]).toMatchObject({ state: 'failed', error: 'Boom' })
  retry(getUploads()[0]!.id)
  await flush()
  expect(getUploads()[0]!.state).toBe('uploading')
  expect(started).toHaveLength(2)
})

test('413 shows the size limit message', async () => {
  await enqueue('w1', target, [file('a')])
  started[0]!.options.onError(failure(413, { code: 'drive_file_too_large', detail: 'The file is larger than the upload limit of this Orbit.' }))
  expect(getUploads()[0]!.error).toBe('This file is larger than the Drive limit')
  expect(uploadErrorMessage(failure(413, { code: 'drive_file_too_large', limit: 5_000_000_000 }))).toBe('This file is larger than the Drive limit (5 GB)')
  expect(uploadErrorMessage(failure(507, { code: 'storage_quota_exceeded' }))).toBe('Not enough storage')
})

test('success reads the item id and goes to done when the item is ready', async () => {
  deps.itemStatus = async () => 'ready'
  await enqueue('w1', target, [file('a')])
  const upload = started[0]!
  upload.options.onAfterResponse({}, { getHeader: (name) => (name.toLowerCase() === 'orbit-item-id' ? 'item-9' : undefined) })
  upload.options.onSuccess()
  expect(getUploads()[0]!.state).toBe('processing')
  await new Promise((resolve) => setTimeout(resolve, 1700))
  expect(getUploads()[0]!.state).toBe('done')
})

test('only a locked upload is retried, and cancel aborts', async () => {
  await enqueue('w1', target, [file('a')])
  const { onShouldRetry, retryDelays } = started[0]!.options
  expect(retryDelays).toEqual([0, 1000, 3000, 5000, 10000])
  expect(onShouldRetry(failure(423, {}))).toBe(true)
  expect(onShouldRetry(failure(507, {}))).toBe(false)
  expect(onShouldRetry(failure(413, {}))).toBe(false)
  cancel(getUploads()[0]!.id)
  expect(started[0]!.aborted).toBe(true)
  expect(getUploads()).toHaveLength(0)
})
