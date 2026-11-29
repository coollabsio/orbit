/**
 * The Drive upload queue of the app, the mirror of the web's `uploadQueue.ts` without folders (the pickers choose
 * files). A module singleton, so an upload goes on while the user moves between screens. At most three files upload
 * at once; a finished upload shows `processing` until the server has stored the bytes.
 */
import { useSyncExternalStore } from 'react'
import { ApiProblem } from '@orbit/api/problem'

import * as driveApi from '../data/drive-api'
import type { OrbitClient } from '../data/orbit'
import type { StoredSession } from '../session'
import type { DrivePickedFile } from './driveLib'
import { createTusUpload, type StartUploadOptions, type UploadHandle } from './tusUpload'

/** At most this many files upload at once. */
export const MAX_PARALLEL = 3
const POLL_MS = 1500
const POLL_TRIES = 80
const SLOW_POLL_MS = 15000

export type UploadState = 'queued' | 'uploading' | 'processing' | 'done' | 'failed'

export interface UploadEntry {
  id: string
  name: string
  size: number
  sent: number
  state: UploadState
  error?: string
}

export interface UploadTarget {
  driveId: string
  parentId: string | null
}

/** Who uploads: the server and bearer token (from `useOrbit().session`) and the client that polls the item. */
export interface UploadSession {
  session: StoredSession
  client: OrbitClient
}

interface Job {
  entry: UploadEntry
  auth: UploadSession
  workspaceId: string
  target: UploadTarget
  file: DrivePickedFile
  handle?: UploadHandle
  cancelled?: boolean
  poll?: ReturnType<typeof setTimeout>
}

/** Seams the tests replace. */
export const deps = {
  createUpload: (options: StartUploadOptions): UploadHandle => createTusUpload(options),
  itemStatus: (auth: UploadSession, workspaceId: string, itemId: string) => driveApi.itemStatus(auth.client, workspaceId, itemId),
  /** Called when a file was stored or its item changed, so the Drive lists refetch. */
  onChanged: (_workspaceId: string) => {},
}

let jobs: Job[] = []
let snapshot: UploadEntry[] = []
const listeners = new Set<() => void>()
let counter = 0

function emit() {
  snapshot = jobs.map((job) => job.entry)
  for (const listener of listeners) listener()
}

function update(job: Job, patch: Partial<UploadEntry>) {
  job.entry = { ...job.entry, ...patch }
  emit()
}

function subscribe(listener: () => void) {
  listeners.add(listener)
  return () => {
    listeners.delete(listener)
  }
}

/** The uploads of this session, in the order they were added. */
export function useUploads(): UploadEntry[] {
  return useSyncExternalStore(subscribe, () => snapshot, () => snapshot)
}

export function getUploads(): UploadEntry[] {
  return snapshot
}

function pump() {
  let running = jobs.filter((job) => job.entry.state === 'uploading').length
  for (const job of jobs) {
    if (running >= MAX_PARALLEL) return
    if (job.entry.state !== 'queued') continue
    running += 1
    start(job)
  }
}

function watchReady(job: Job, itemId: string, tries = 0) {
  // Poll often at first, then slowly: a big file can take a while to move into the blob store.
  job.poll = setTimeout(async () => {
    if (job.cancelled) return
    try {
      const status = await deps.itemStatus(job.auth, job.workspaceId, itemId)
      if (job.cancelled) return
      if (status === 'ready') {
        update(job, { state: 'done' })
        deps.onChanged(job.workspaceId)
        return
      }
      if (status !== 'processing') {
        update(job, { state: 'failed', error: 'The file could not be processed.' })
        deps.onChanged(job.workspaceId)
        return
      }
    } catch (error) {
      if (error instanceof ApiProblem && error.status === 404) {
        update(job, { state: 'failed', error: 'File was removed' })
        deps.onChanged(job.workspaceId)
        return
      }
      // The next try asks again.
    }
    watchReady(job, itemId, tries + 1)
  }, tries < POLL_TRIES ? POLL_MS : SLOW_POLL_MS)
}

function start(job: Job) {
  const { file } = job
  let itemId: string | undefined
  update(job, { state: 'uploading', sent: 0, error: undefined })
  const handle = deps.createUpload({
    session: job.auth.session,
    workspaceId: job.workspaceId,
    driveId: job.target.driveId,
    parentId: job.target.parentId,
    file,
    onProgress: (sent, total) => {
      if (job.cancelled) return
      // the real size is known once the library has read the file
      update(job, { sent, ...(total > 0 && total !== job.entry.size ? { size: total } : {}) })
    },
    onItemId: (id) => {
      itemId = id
    },
    onSuccess: () => {
      if (job.cancelled) return
      update(job, { state: 'processing', sent: job.entry.size })
      deps.onChanged(job.workspaceId)
      pump()
      if (itemId) watchReady(job, itemId)
      else update(job, { state: 'done' })
    },
    onError: (error) => {
      if (job.cancelled) return
      update(job, { state: 'failed', error })
      pump()
    },
  })
  job.handle = handle
  handle.start()
}

/** Queues the picked files into `target`. Nothing is read into memory here: the library streams each file from its uri. */
export function enqueue(auth: UploadSession, workspaceId: string, target: UploadTarget, picked: DrivePickedFile[]): void {
  for (const file of picked) {
    counter += 1
    jobs.push({ auth, workspaceId, target, file, entry: { id: `upload-${counter}`, name: file.name, size: file.size ?? 0, sent: 0, state: 'queued' } })
  }
  emit()
  pump()
}

export function cancel(id: string) {
  const job = jobs.find((candidate) => candidate.entry.id === id)
  if (!job) return
  job.cancelled = true
  // terminates the upload on the server too
  void job.handle?.abort()
  if (job.poll) clearTimeout(job.poll)
  jobs = jobs.filter((candidate) => candidate !== job)
  emit()
  pump()
}

/**
 * Sign-out and a workspace switch: cancels every upload (and removes it on the server while the token still works) and
 * drops the jobs, which hold the session token. The queue is empty at once; the promise settles when the server has
 * answered, or after `waitMs` (an unreachable server must not hold up a sign-out).
 */
export async function cancelAll(waitMs = 3000): Promise<void> {
  const all = jobs
  const ended: Promise<void>[] = []
  jobs = []
  for (const job of all) {
    job.cancelled = true
    if (job.handle) ended.push(job.handle.abort())
    if (job.poll) clearTimeout(job.poll)
  }
  emit()
  if (ended.length === 0) return
  let timer: ReturnType<typeof setTimeout> | undefined
  await Promise.race([Promise.allSettled(ended), new Promise((resolve) => (timer = setTimeout(resolve, waitMs)))])
  clearTimeout(timer)
}

export function retry(id: string) {
  const job = jobs.find((candidate) => candidate.entry.id === id)
  if (!job || job.entry.state !== 'failed') return
  job.cancelled = false
  update(job, { state: 'queued', sent: 0, error: undefined })
  pump()
}

/** Removes the finished and failed rows. */
export function clearFinished() {
  for (const job of jobs) if (job.entry.state === 'done' || job.entry.state === 'failed') job.cancelled = true
  jobs = jobs.filter((job) => job.entry.state !== 'done' && job.entry.state !== 'failed')
  emit()
}

/** Test helper: forgets every upload. */
export function resetUploads() {
  for (const job of jobs) if (job.poll) clearTimeout(job.poll)
  jobs = []
  emit()
}
