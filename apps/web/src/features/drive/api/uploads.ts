import * as tus from 'tus-js-client'
import { apiClient, CONTRACT_ID } from '@/api/client'
import { formatBytes } from '../driveLib'
import { createDriveFolder, getDriveItem } from '@orbit/api/generated/sdk.gen'
import type { DriveCreateFolderBody, DriveItem } from '@orbit/api/generated/types.gen'

const MIB = 1024 * 1024
/** A chunk is one S3 part: an upload has at most 10,000 of them. */
const MAX_PARTS = 10_000

/** Chunks of 32 MiB, larger for a file with more than 10,000 of these. The server takes at most 64 MiB. */
export const chunkSize = (bytes: number) => Math.min(64 * MIB, Math.max(32 * MIB, Math.ceil(bytes / MAX_PARTS / MIB) * MIB))

const RETRY_DELAYS = [0, 1000, 3000, 5000, 10000]

export function uploadEndpoint(workspaceId: string): string {
  return `${globalThis.location?.origin ?? ''}/api/v1/workspaces/${workspaceId}/drive/uploads`
}

export interface StartUploadOptions {
  workspaceId: string
  driveId: string
  parentId: string | null
  file: File
  onProgress: (sent: number, total: number) => void
  /** The id of the new item, read from the `Orbit-Item-Id` header of the last response. */
  onItemId: (itemId: string) => void
  onSuccess: () => void
  onError: (message: string) => void
}

export interface UploadHandle {
  start: () => void
  abort: () => void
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

/** A resumable (tus) upload of one file. It retries only a locked upload (423), a lost connection and a gateway error. */
export function createTusUpload(options: StartUploadOptions): UploadHandle {
  const { file } = options
  const upload = new tus.Upload(file, {
    endpoint: uploadEndpoint(options.workspaceId),
    chunkSize: chunkSize(file.size),
    retryDelays: RETRY_DELAYS,
    // The default fingerprint ignores the target, so the same file sent to another folder would resume (and land
    // in) the first folder's upload.
    fingerprint: async (_file, tusOptions) =>
      JSON.stringify(['orbit-drive', options.workspaceId, options.driveId, options.parentId ?? 'root', file.name, file.type, file.size, file.lastModified, tusOptions.endpoint]),
    metadata: { drive_id: options.driveId, parent_id: options.parentId ?? '', name: file.name, type: file.type },
    headers: { 'X-Orbit-Contract': CONTRACT_ID },
    storeFingerprintForResuming: true,
    removeFingerprintOnSuccess: true,
    onShouldRetry: (error) => {
      const status = error.originalResponse?.getStatus()
      return status === undefined || status === 409 || status === 423 || status === 502 || status === 503 || status === 504
    },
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
      // Continue an interrupted upload of the same file when the browser remembers one.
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
      upload.abort(true).catch(() => {})
    },
  }
}

export async function createFolderRequest(workspaceId: string, body: DriveCreateFolderBody): Promise<DriveItem> {
  const { data } = await createDriveFolder({ client: apiClient, path: { workspace_id: workspaceId }, body, throwOnError: true })
  if (!data) throw new Error('Create folder response was empty.')
  return data
}

/** The status of an uploaded item: `processing` until the server stored the bytes. */
export async function fetchItemStatus(workspaceId: string, itemId: string): Promise<DriveItem['status']> {
  const { data } = await getDriveItem({ client: apiClient, path: { workspace_id: workspaceId, item_id: itemId }, throwOnError: true })
  if (!data) throw new Error('Item response was empty.')
  return data.item.status
}

