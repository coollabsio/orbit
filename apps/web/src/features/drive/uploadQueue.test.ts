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
  fingerprint: (file: File, options: { endpoint: string }) => Promise<string>
  chunkSize: number
}

const started: FakeUpload[] = []
const log: string[] = []

class FakeUpload {
  aborted = false
  terminated: boolean | undefined
  file: File
  options: Options
  constructor(file: File, options: Options) {
    this.file = file
    this.options = options
  }
  findPreviousUploads() {
    return Promise.resolve([])
  }
  resumeFromPreviousUpload() {}
  start() {
    log.push(`upload:${this.file.name}`)
    started.push(this)
  }
  abort(terminate?: boolean) {
    this.aborted = true
    this.terminated = terminate
    return Promise.resolve()
  }
}
mock.module('tus-js-client', () => ({ Upload: FakeUpload }))

const { enqueue: rawEnqueue, cancel, retry, getUploads, resetUploads, deps, MAX_PARALLEL } = await import('./uploadQueue')
const { chunkSize, uploadErrorMessage } = await import('./api/uploads')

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

test('a chunk grows so that a large file has at most 10,000 of them', () => {
  const mib = 1024 * 1024
  expect(chunkSize(0)).toBe(32 * mib)
  expect(chunkSize(320_000 * mib)).toBe(32 * mib)
  expect(chunkSize(320_000 * mib + 1)).toBe(33 * mib)
  expect(chunkSize(1_000_000 * mib)).toBe(64 * mib)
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
  expect(uploadErrorMessage(failure(413, { code: 'storage_quota_exceeded' }))).toBe('Not enough storage')
})

test('success reads the item id and goes to done when the item is ready', async () => {
  deps.itemStatus = async () => 'ready'
  await enqueue('w1', target, [file('a')])
  const upload = started[0]!
  upload.options.onAfterResponse({ getMethod: () => 'PATCH' }, { getHeader: (name) => (name.toLowerCase() === 'orbit-item-id' ? 'item-9' : undefined) })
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
  expect(onShouldRetry(failure(409, {}))).toBe(true)
  expect(onShouldRetry(failure(413, {}))).toBe(false)
  cancel(getUploads()[0]!.id)
  expect(started[0]!.aborted).toBe(true)
  expect(started[0]!.terminated).toBe(true)
  expect(getUploads()).toHaveLength(0)
})

test('the fingerprint includes the target, so another folder never resumes an upload', async () => {
  const same = file('a')
  await enqueue('w1', { driveId: 'd1', parentId: 'f1' }, [same])
  await enqueue('w1', { driveId: 'd1', parentId: 'f2' }, [same])
  const [a, b] = await Promise.all(started.map((upload) => upload.options.fingerprint(same, { endpoint: 'e' })))
  expect(a).not.toBe(b)
})

test('a failed HEAD on resume throws, so it is retried and never creates a second upload', async () => {
  await enqueue('w1', target, [file('a')])
  const { onAfterResponse } = started[0]!.options as unknown as { onAfterResponse: (req: unknown, res: unknown) => void }
  const head = { getMethod: () => 'HEAD' }
  const response = (status: number) => ({ getStatus: () => status, getHeader: () => undefined })
  expect(() => onAfterResponse(head, response(503))).toThrow()
  expect(() => onAfterResponse(head, response(404))).not.toThrow()
  expect(() => onAfterResponse({ getMethod: () => 'PATCH' }, response(500))).not.toThrow()
  // tus-js-client reports the throw as an error without a response, which onShouldRetry retries.
  expect(started[0]!.options.onShouldRetry(Object.assign(new Error('x'), { originalResponse: null }))).toBe(true)
})

test('a folder that cannot be created fails only its files', async () => {
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const body = (await (input as Request).json()) as { name: string }
    if (body.name === 'bad') return Response.json({ code: 'x', detail: 'No access', status: 403, title: 't', type: 't', instance: 'i', request_id: 'r' }, { status: 403, headers: { 'content-type': 'application/problem+json' } })
    return Response.json({ id: `id-${body.name}`, kind: 'folder', name: body.name })
  }) as unknown as typeof fetch
  await enqueue('w1', target, [file('x', 'bad/x'), file('y', 'good/y'), file('z')])
  expect(getUploads().map((entry) => [entry.name, entry.state, entry.canRetry])).toEqual([
    ['x', 'failed', false],
    ['y', 'uploading', undefined],
    ['z', 'uploading', undefined],
  ])
  expect(getUploads()[0]!.error).toBe('No access')
})

test('a missing item fails the row instead of claiming done', async () => {
  const { ApiProblem } = await import('@orbit/api/problem')
  deps.itemStatus = async () => {
    throw new ApiProblem({ code: 'drive_not_found', detail: 'gone', status: 404, title: 't', type: 't', instance: 'i', request_id: 'r' })
  }
  await enqueue('w1', target, [file('a')])
  started[0]!.options.onAfterResponse({ getMethod: () => 'PATCH' }, { getHeader: () => 'item-1' })
  started[0]!.options.onSuccess()
  await new Promise((resolve) => setTimeout(resolve, 1700))
  expect(getUploads()[0]).toMatchObject({ state: 'failed', error: 'File was removed' })
})
