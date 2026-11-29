/**
 * One resumable (tus) upload of a picked file, the mirror of the web's `api/uploads.ts`.
 *
 * File source: tus-js-client's React Native path. Given `{ uri, … }` it fetches the uri with an XMLHttpRequest as a
 * `blob`, which React Native keeps in its native blob store: the bytes are not copied into JS memory, and each
 * chunk is `blob.slice()`, sent natively. The session token goes in the `Authorization` header only.
 */
import * as tus from 'tus-js-client'
import { CONTRACT_ID } from '@orbit/api/generated/contract'

import type { StoredSession } from '../session'
import { type DrivePickedFile, formatBytes } from './driveLib'

const MIB = 1024 * 1024
/** A chunk is one S3 part: an upload has at most 10,000 of them. */
const MAX_PARTS = 10_000

/** Chunks of 32 MiB, larger for a file with more than 10,000 of these. The server takes at most 64 MiB. */
export const chunkSize = (bytes: number) => Math.min(64 * MIB, Math.max(32 * MIB, Math.ceil(bytes / MAX_PARTS / MIB) * MIB))

export const RETRY_DELAYS = [0, 1000, 3000, 5000, 10000]

export function uploadEndpoint(server: string, workspaceId: string): string {
  return `${server.replace(/\/+$/, '')}/api/v1/workspaces/${workspaceId}/drive/uploads`
}

export interface StartUploadOptions {
  session: StoredSession
  workspaceId: string
  driveId: string
  parentId: string | null
  file: DrivePickedFile
  onProgress: (sent: number, total: number) => void
  /** The id of the new item, read from the `Orbit-Item-Id` header of the last response. */
  onItemId: (itemId: string) => void
  onSuccess: () => void
  onError: (message: string) => void
}

export interface UploadHandle {
  start: () => void
  /** Resolves when the server was told to drop the upload, or that failed. */
  abort: () => Promise<void>
}

type TusError = Error & { originalResponse?: tus.DetailedError['originalResponse'] }

function problemOf(error: TusError): { status: number | null; code: string | null; detail: string | null; body: Record<string, unknown> } {
  const response = error.originalResponse
  if (!response) return { status: null, code: null, detail: null, body: {} }
  let body: Record<string, unknown> = {}
  try {
    const parsed: unknown = JSON.parse(response.getBody())
    if (parsed && typeof parsed === 'object') body = parsed as Record<string, unknown>
  } catch {
    // The body is not a problem document.
  }
  return {
    status: response.getStatus(),
    code: typeof body.code === 'string' ? body.code : null,
    detail: typeof body.detail === 'string' ? body.detail : null,
    body,
  }
}

/** What to tell the user about a failed upload. */
export function uploadErrorMessage(error: unknown): string {
  const { status, code, detail, body } = problemOf(error as TusError)
  if (status === 413 && code === 'storage_quota_exceeded') return 'Not enough storage'
  if (status === 413 && (code === null || code === 'drive_file_too_large')) {
    const limit = [body.limit, body.max_bytes, body.limit_bytes].find((value): value is number => typeof value === 'number' && value > 0)
    return limit ? `This file is larger than the Drive limit (${formatBytes(limit)})` : 'This file is larger than the Drive limit'
  }
  if (detail) return detail
  return error instanceof Error && error.message ? error.message : 'The upload failed.'
}

/** React Native has no `localStorage`, so the library would not remember uploads: this keeps them until the app stops. */
export function memoryUrlStorage(): tus.UploadOptions['urlStorage'] {
  const entries = new Map<string, tus.PreviousUpload>()
  return {
    findAllUploads: async () => [...entries.values()],
    findUploadsByFingerprint: async (fingerprint) => [...entries.entries()].filter(([key]) => key.startsWith(`tus::${fingerprint}::`)).map(([, upload]) => upload),
    removeUpload: async (key) => {
      entries.delete(key)
    },
    addUpload: async (fingerprint, upload) => {
      const key = `tus::${fingerprint}::${Math.round(Math.random() * 1e12)}`
      entries.set(key, { ...upload, urlStorageKey: key })
      return key
    },
  }
}

const urlStorage = memoryUrlStorage()

/** Whether tus-js-client retries a failed request: no response (a lost connection), a locked upload (423) or a gateway error. Never 413. */
export function shouldRetry(error: TusError): boolean {
  const status = error.originalResponse?.getStatus()
  return status === undefined || status === 409 || status === 423 || status === 502 || status === 503 || status === 504
}

export function createTusUpload(options: StartUploadOptions): UploadHandle {
  const { file, session } = options
  const endpoint = uploadEndpoint(session.server, options.workspaceId)
  const source = { uri: file.uri, name: file.name, type: file.mimeType, size: file.size }
  const upload = new tus.Upload(source as unknown as Blob, {
    endpoint,
    chunkSize: chunkSize(file.size ?? 0),
    retryDelays: RETRY_DELAYS,
    urlStorage,
    // The default fingerprint ignores the target, so the same file sent to another folder would resume (and land
    // in) the first folder's upload.
    fingerprint: async (_file, tusOptions) =>
      JSON.stringify(['orbit-drive', options.workspaceId, options.driveId, options.parentId ?? 'root', file.name, file.mimeType, file.size ?? null, file.lastModified ?? file.uri, tusOptions.endpoint]),
    metadata: { drive_id: options.driveId, parent_id: options.parentId ?? '', name: file.name, type: file.mimeType },
    headers: { Authorization: `Bearer ${session.token}`, 'X-Orbit-Contract': CONTRACT_ID },
    storeFingerprintForResuming: true,
    removeFingerprintOnSuccess: true,
    onShouldRetry: shouldRetry,
    onAfterResponse: (request, response) => {
      // The library creates a new upload when the HEAD of a resume fails. Only 404 and 410 may do that: a server
      // error throws, which the library reports as a retryable error and then sends the HEAD again.
      if (request.getMethod() === 'HEAD' && response.getStatus() >= 500) throw new Error(`The server could not resume the upload (${response.getStatus()}).`)
      const itemId = response.getHeader('Orbit-Item-Id')
      if (itemId) options.onItemId(itemId)
    },
    onProgress: options.onProgress,
    onSuccess: () => options.onSuccess(),
    onError: (error) => options.onError(uploadErrorMessage(error)),
  })
  let aborted = false
  return {
    start: () => {
      // Continue an interrupted upload of the same file and target when this run remembers one.
      upload
        .findPreviousUploads()
        .then((previous) => {
          if (previous[0]) upload.resumeFromPreviousUpload(previous[0])
        })
        .catch(() => {})
        .finally(() => {
          if (!aborted) upload.start()
        })
    },
    // The user cancelled: also remove the upload on the server.
    abort: () => {
      aborted = true
      return upload.abort(true).catch(() => {})
    },
  }
}
