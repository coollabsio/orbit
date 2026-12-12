import { useSyncExternalStore } from 'react'
import { ApiProblem } from '@orbit/api/problem'
import { createFolderRequest, createTusUpload, fetchItemStatus, type StartUploadOptions, type UploadHandle } from './api/uploads'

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
  /** False for a file whose folder could not be created: adding it again is the way to retry. */
  canRetry?: boolean
}

export interface UploadTarget {
  driveId: string
  parentId: string | null
}

type Source = File | FileSystemEntry

interface Job {
  entry: UploadEntry
  workspaceId: string
  target: UploadTarget
  /** Dropped once the upload is done, so the browser can free it. */
  file?: File
  handle?: UploadHandle
  cancelled?: boolean
  poll?: ReturnType<typeof setTimeout>
}

/** Seams the tests replace. */
export const deps = {
  createUpload: (options: StartUploadOptions): UploadHandle => createTusUpload(options),
  createFolder: createFolderRequest,
  itemStatus: fetchItemStatus,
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
      const status = await deps.itemStatus(job.workspaceId, itemId)
      if (job.cancelled) return
      if (status === 'ready') {
        job.file = undefined
        update(job, { state: 'done' })
        deps.onChanged(job.workspaceId)
        return
      }
      if (status !== 'processing') {
        job.file = undefined
        update(job, { state: 'failed', error: 'The file could not be processed.', canRetry: false })
        deps.onChanged(job.workspaceId)
        return
      }
    } catch (error) {
      if (error instanceof ApiProblem && error.status === 404) {
        job.file = undefined
        update(job, { state: 'failed', error: 'File was removed', canRetry: false })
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
  if (!file) return
  let itemId: string | undefined
  update(job, { state: 'uploading', sent: 0, error: undefined })
  const handle = deps.createUpload({
    workspaceId: job.workspaceId,
    driveId: job.target.driveId,
    parentId: job.target.parentId,
    file,
    onProgress: (sent) => {
      if (!job.cancelled) update(job, { sent })
    },
    onItemId: (id) => {
      itemId = id
    },
    onSuccess: () => {
      if (job.cancelled) return
      update(job, { state: 'processing', sent: file.size })
      deps.onChanged(job.workspaceId)
      pump()
      if (itemId) watchReady(job, itemId)
      else {
        job.file = undefined
        update(job, { state: 'done' })
      }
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

/** One file with the folders above it (`path`, from the root of the dropped tree). */
interface Planned {
  file: File
  path: string[]
}

function isEntry(source: Source): source is FileSystemEntry {
  return typeof (source as FileSystemEntry).isFile === 'boolean'
}

async function readAll(reader: FileSystemDirectoryReader): Promise<FileSystemEntry[]> {
  const all: FileSystemEntry[] = []
  for (;;) {
    const batch = await new Promise<FileSystemEntry[]>((resolve, reject) => reader.readEntries(resolve, reject))
    if (batch.length === 0) return all
    all.push(...batch)
  }
}

/** Flattens dropped entries and picked files into files with their folder path, and the folder paths (empty ones too). */
async function plan(sources: Source[]): Promise<{ files: Planned[]; folders: string[][] }> {
  const files: Planned[] = []
  const folders: string[][] = []
  const walk = async (entry: FileSystemEntry, path: string[]) => {
    if (entry.isFile) {
      const file = await new Promise<File>((resolve, reject) => (entry as FileSystemFileEntry).file(resolve, reject))
      files.push({ file, path })
      return
    }
    const next = [...path, entry.name]
    folders.push(next)
    for (const child of await readAll((entry as FileSystemDirectoryEntry).createReader())) await walk(child, next)
  }
  for (const source of sources) {
    if (isEntry(source)) {
      await walk(source, [])
      continue
    }
    // A file picked with a folder input knows its path.
    const relative = (source as File & { webkitRelativePath?: string }).webkitRelativePath
    const parts = relative ? relative.split('/').filter(Boolean) : []
    const path = parts.slice(0, -1)
    for (let depth = 1; depth <= path.length; depth += 1) folders.push(path.slice(0, depth))
    files.push({ file: source, path })
  }
  return { files, folders }
}

/**
 * Queues files (or dropped folders) into `target`. A folder tree is created first, a folder at a time from the top;
 * the server renames a taken name, so the ids it returns are used for the files below.
 */
export async function enqueue(workspaceId: string, target: UploadTarget, sources: Source[]): Promise<void> {
  const { files, folders } = await plan(sources)
  const ids = new Map<string, string | null>([['', target.parentId]])
  const key = (path: string[]) => JSON.stringify(path)
  const ordered = [...new Map(folders.map((path) => [key(path), path])).values()].sort((a, b) => a.length - b.length)
  // A folder that could not be created fails the files below it; the rest goes on.
  const failed = new Map<string, string>()
  for (const path of ordered) {
    const parentKey = key(path.slice(0, -1))
    const inherited = failed.get(parentKey)
    if (inherited) {
      failed.set(key(path), inherited)
      continue
    }
    try {
      const created = await deps.createFolder(workspaceId, { drive_id: target.driveId, name: path[path.length - 1] ?? '', parent_id: ids.get(parentKey) ?? null })
      ids.set(key(path), created.id)
    } catch (error) {
      failed.set(key(path), error instanceof Error && error.message ? error.message : 'The folder could not be created.')
    }
  }
  for (const { file, path } of files) {
    counter += 1
    const folderError = path.length === 0 ? undefined : failed.get(key(path))
    const parentId = path.length === 0 ? target.parentId : (ids.get(key(path)) ?? target.parentId)
    const base = { id: `upload-${counter}`, name: file.name, size: file.size, sent: 0 }
    jobs.push({
      workspaceId,
      target: { driveId: target.driveId, parentId },
      file,
      entry: folderError ? { ...base, state: 'failed', error: folderError, canRetry: false } : { ...base, state: 'queued' },
    })
  }
  emit()
  pump()
}

export function cancel(id: string) {
  const job = jobs.find((candidate) => candidate.entry.id === id)
  if (!job) return
  job.cancelled = true
  job.handle?.abort()
  if (job.poll) clearTimeout(job.poll)
  jobs = jobs.filter((candidate) => candidate !== job)
  emit()
  pump()
}

export function retry(id: string) {
  const job = jobs.find((candidate) => candidate.entry.id === id)
  if (!job || job.entry.state !== 'failed' || job.entry.canRetry === false || !job.file) return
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
