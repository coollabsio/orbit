import { afterEach, beforeEach, expect, mock, test } from 'bun:test'

interface Options {
  metadata: Record<string, string>
  headers: Record<string, string>
  endpoint: string
  onProgress: (sent: number, total: number) => void
  onSuccess: () => void
  onError: (error: Error) => void
  onAfterResponse: (req: unknown, res: unknown) => void
  onShouldRetry: (error: unknown) => boolean
  retryDelays: number[]
  fingerprint: (file: unknown, options: { endpoint: string }) => Promise<string>
  chunkSize: number
  storeFingerprintForResuming: boolean
}

const started: FakeUpload[] = []

class FakeUpload {
  aborted = false
  terminated: boolean | undefined
  constructor(
    public file: { uri: string; name: string },
    public options: Options,
  ) {}
  findPreviousUploads() {
    return Promise.resolve([])
  }
  resumeFromPreviousUpload() {}
  start() {
    started.push(this)
  }
  abort(terminate?: boolean) {
    this.aborted = true
    this.terminated = terminate
    return Promise.resolve()
  }
}
mock.module('tus-js-client', () => ({ Upload: FakeUpload }))

const { enqueue, cancel, cancelAll, retry, getUploads, resetUploads, deps, MAX_PARALLEL } = await import('./uploadQueue')
const { chunkSize, uploadErrorMessage, uploadEndpoint } = await import('./tusUpload')

const flush = () => new Promise((resolve) => setTimeout(resolve, 0))
const originalDeps = { ...deps }
const auth = { session: { server: 'https://orbit.test/', token: 'secret-token' }, client: {} as never }
const file = (name: string, lastModified?: number) => ({ name, mimeType: 'text/plain', uri: `file:///cache/${name}`, size: 1, lastModified })
const target = { driveId: 'd1', parentId: null }
const failure = (status: number, body: unknown) => Object.assign(new Error('tus failed'), { originalResponse: { getStatus: () => status, getBody: () => JSON.stringify(body) } })
const response = (status: number, headers: Record<string, string> = {}) => ({ getStatus: () => status, getHeader: (name: string) => headers[name.toLowerCase()] ?? undefined })

beforeEach(() => {
  started.length = 0
  resetUploads()
  deps.itemStatus = async () => 'processing'
})
afterEach(() => {
  Object.assign(deps, originalDeps)
  resetUploads()
})

test('mobile queue runs at most three', async () => {
  enqueue(auth, 'w1', target, ['a', 'b', 'c', 'd', 'e'].map((name) => file(name)))
  await flush()
  expect(MAX_PARALLEL).toBe(3)
  expect(started).toHaveLength(3)
  expect(getUploads().map((entry) => entry.state)).toEqual(['uploading', 'uploading', 'uploading', 'queued', 'queued'])
  started[0]!.options.onSuccess()
  await flush()
  expect(started).toHaveLength(4)
})

test('the upload reads the uri, sends the bearer token and contract, and never the token in the url', async () => {
  enqueue(auth, 'w1', { driveId: 'd1', parentId: 'f1' }, [file('a')])
  await flush()
  const upload = started[0]!
  expect(upload.file.uri).toBe('file:///cache/a')
  expect(upload.options.endpoint).toBe('https://orbit.test/api/v1/workspaces/w1/drive/uploads')
  expect(uploadEndpoint('https://orbit.test///', 'w1')).toBe('https://orbit.test/api/v1/workspaces/w1/drive/uploads')
  expect(upload.options.headers.Authorization).toBe('Bearer secret-token')
  expect(upload.options.headers['X-Orbit-Contract']).toBeTruthy()
  expect(upload.options.endpoint).not.toContain('secret-token')
  expect(upload.options.metadata).toEqual({ drive_id: 'd1', parent_id: 'f1', name: 'a', type: 'text/plain' })
  expect(upload.options.chunkSize).toBe(32 * 1024 * 1024)
  expect(upload.options.storeFingerprintForResuming).toBe(true)
  expect(upload.options.retryDelays).toEqual([0, 1000, 3000, 5000, 10000])
})

test('the fingerprint includes the target, so another folder never resumes an upload', async () => {
  const same = file('a', 5)
  enqueue(auth, 'w1', { driveId: 'd1', parentId: 'f1' }, [same])
  enqueue(auth, 'w1', { driveId: 'd1', parentId: 'f2' }, [same])
  await flush()
  const [a, b] = await Promise.all(started.map((upload) => upload.options.fingerprint(same, { endpoint: 'e' })))
  expect(a).not.toBe(b)
  expect(a).toContain('"f1"')
})

test('retries only no response, 409, 423, 502, 503 and 504; never 413', async () => {
  enqueue(auth, 'w1', target, [file('a')])
  await flush()
  const { onShouldRetry } = started[0]!.options
  for (const status of [409, 423, 502, 503, 504]) expect(onShouldRetry(failure(status, {}))).toBe(true)
  for (const status of [400, 401, 404, 413, 500]) expect(onShouldRetry(failure(status, {}))).toBe(false)
  expect(onShouldRetry(Object.assign(new Error('network'), { originalResponse: null }))).toBe(true)
})

test('a failed HEAD on resume throws, so it is retried and never creates a second upload', async () => {
  enqueue(auth, 'w1', target, [file('a')])
  await flush()
  const { onAfterResponse } = started[0]!.options
  const head = { getMethod: () => 'HEAD' }
  expect(() => onAfterResponse(head, response(503))).toThrow()
  expect(() => onAfterResponse(head, response(500))).toThrow()
  expect(() => onAfterResponse(head, response(404))).not.toThrow()
  expect(() => onAfterResponse({ getMethod: () => 'PATCH' }, response(500))).not.toThrow()
})

test('cancel terminates the upload on the server', async () => {
  enqueue(auth, 'w1', target, [file('a')])
  await flush()
  cancel(getUploads()[0]!.id)
  expect(started[0]!.aborted).toBe(true)
  expect(started[0]!.terminated).toBe(true)
  expect(getUploads()).toHaveLength(0)
})

test('error messages: size limit, storage, problem detail', async () => {
  enqueue(auth, 'w1', target, [file('a')])
  await flush()
  started[0]!.options.onError(failure(413, { code: 'drive_file_too_large', detail: 'The file is larger than the upload limit of this Orbit.' }))
  expect(getUploads()[0]).toMatchObject({ state: 'failed', error: 'This file is larger than the Drive limit' })
  expect(uploadErrorMessage(failure(413, { code: 'drive_file_too_large', limit: 5_000_000_000 }))).toBe('This file is larger than the Drive limit (5 GB)')
  expect(uploadErrorMessage(failure(413, { code: 'storage_quota_exceeded' }))).toBe('Not enough storage')
  expect(uploadErrorMessage(failure(500, { detail: 'Boom' }))).toBe('Boom')
  retry(getUploads()[0]!.id)
  await flush()
  expect(getUploads()[0]!.state).toBe('uploading')
  expect(started).toHaveLength(2)
})

test('success reads the item id, shows processing, and polls until ready', async () => {
  const seen: string[] = []
  deps.itemStatus = async (_auth, _workspaceId, itemId) => {
    seen.push(itemId)
    return 'ready'
  }
  enqueue(auth, 'w1', target, [file('a')])
  await flush()
  const upload = started[0]!
  upload.options.onAfterResponse({ getMethod: () => 'PATCH' }, response(204, { 'orbit-item-id': 'item-9' }))
  upload.options.onSuccess()
  expect(getUploads()[0]!.state).toBe('processing')
  await new Promise((resolve) => setTimeout(resolve, 1700))
  expect(seen).toEqual(['item-9'])
  expect(getUploads()[0]!.state).toBe('done')
})

test('a missing item fails the row instead of claiming done', async () => {
  const { ApiProblem } = await import('@orbit/api/problem')
  deps.itemStatus = async () => {
    throw new ApiProblem({ code: 'drive_not_found', detail: 'gone', status: 404, title: 't', type: 't', instance: 'i', request_id: 'r' })
  }
  enqueue(auth, 'w1', target, [file('a')])
  await flush()
  started[0]!.options.onAfterResponse({ getMethod: () => 'PATCH' }, response(204, { 'orbit-item-id': 'item-1' }))
  started[0]!.options.onSuccess()
  await new Promise((resolve) => setTimeout(resolve, 1700))
  expect(getUploads()[0]).toMatchObject({ state: 'failed', error: 'File was removed' })
})

test('cancelAll stops every upload, terminates them on the server and drops the queue with its token', async () => {
  const total = MAX_PARALLEL + 2
  enqueue(auth, 'w1', target, Array.from({ length: total }, (_, index) => file(`f${index}`)))
  await flush()
  expect(started).toHaveLength(MAX_PARALLEL)
  cancelAll()
  expect(getUploads()).toEqual([])
  expect(started.every((upload) => upload.aborted && upload.terminated === true)).toBe(true)
  // the queued files never start, and a late callback of a cancelled upload changes nothing
  await flush()
  expect(started).toHaveLength(MAX_PARALLEL)
  started[0]!.options.onSuccess()
  expect(getUploads()).toEqual([])
  // a later enqueue works again
  enqueue(auth, 'w1', target, [file('again')])
  await flush()
  expect(getUploads()).toHaveLength(1)
})

test('cancelAll waits for the server to drop the uploads, but not for long', async () => {
  let drop = () => {}
  const aborts = [new Promise<void>((resolve) => (drop = resolve)), new Promise<void>(() => {})]
  deps.createUpload = () => ({ start: () => {}, abort: () => aborts.shift()! })
  const settled = { value: false }
  enqueue(auth, 'w1', target, [file('a')])
  const first = cancelAll().then(() => (settled.value = true))
  expect(getUploads()).toEqual([])
  await flush()
  expect(settled.value).toBe(false)
  drop()
  await first
  // a server that never answers does not hold up the sign-out
  enqueue(auth, 'w1', target, [file('b')])
  await cancelAll(10)
  // nothing to cancel: at once
  await cancelAll()
})

test('a chunk grows so that a large file has at most 10,000 of them', () => {
  const mib = 1024 * 1024
  expect(chunkSize(0)).toBe(32 * mib)
  expect(chunkSize(320_000 * mib + 1)).toBe(33 * mib)
  expect(chunkSize(1_000_000 * mib)).toBe(64 * mib)
})
