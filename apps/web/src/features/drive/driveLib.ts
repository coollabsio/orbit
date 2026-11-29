import type { ComponentType } from 'react'
import { DocumentCode, DocumentText, Gallery, Headphone, Document as FileIcon, VideoPlay } from 'reicon-react'
import type { Drive, DriveItem } from '@orbit/api/generated/types.gen'

export type ViewerKind = 'image' | 'video' | 'audio' | 'pdf' | 'text' | 'markdown' | 'none'

/** The largest text file the viewer loads in full (2 MB). */
export const TEXT_PREVIEW_MAX = 2_000_000

const IMAGE_EXT = new Set(['png', 'jpg', 'jpeg', 'gif', 'webp', 'avif', 'bmp', 'ico'])
const VIDEO_EXT = new Set(['mp4', 'webm', 'mov', 'm4v', 'ogv'])
const AUDIO_EXT = new Set(['mp3', 'wav', 'ogg', 'oga', 'm4a', 'aac', 'flac', 'opus'])
const MARKDOWN_EXT = new Set(['md', 'markdown', 'mdx'])
const TEXT_EXT = new Set([
  'txt', 'log', 'json', 'jsonc', 'yaml', 'yml', 'toml', 'ini', 'env', 'csv', 'tsv', 'xml', 'css', 'js', 'mjs', 'cjs', 'ts', 'tsx', 'jsx',
  'rs', 'go', 'py', 'rb', 'java', 'kt', 'swift', 'c', 'h', 'cc', 'cpp', 'hpp', 'cs', 'php', 'sh', 'bash', 'zsh', 'sql', 'lua', 'vue', 'svelte',
])
const TEXT_TYPES = new Set(['application/json', 'application/xml', 'application/javascript', 'application/x-yaml', 'application/yaml', 'application/toml', 'application/x-sh', 'application/sql'])

const extensionOf = (name: string) => {
  const dot = name.lastIndexOf('.')
  return dot < 0 ? '' : name.slice(dot + 1).toLowerCase()
}

/**
 * How the file viewer shows a file. SVG and HTML are `none` on purpose: they can run scripts, so they are only
 * downloaded, never rendered in the app's origin. An unknown media type falls back to the file extension.
 */
export function viewerKind(mediaType: string | null | undefined, name: string): ViewerKind {
  const type = (mediaType ?? '').split(';')[0]!.trim().toLowerCase()
  const ext = extensionOf(name)
  if (type === 'image/svg+xml' || ext === 'svg' || type === 'text/html' || ext === 'html' || ext === 'htm') return 'none'
  if (type === 'text/markdown' || type === 'text/x-markdown' || MARKDOWN_EXT.has(ext)) return 'markdown'
  if (type.startsWith('image/')) return 'image'
  if (type.startsWith('video/')) return 'video'
  if (type.startsWith('audio/')) return 'audio'
  if (type === 'application/pdf') return 'pdf'
  if (type.startsWith('text/') || TEXT_TYPES.has(type) || type.endsWith('+json') || type.endsWith('+xml')) return 'text'
  if (type && type !== 'application/octet-stream') return 'none'
  if (IMAGE_EXT.has(ext)) return 'image'
  if (VIDEO_EXT.has(ext)) return 'video'
  if (AUDIO_EXT.has(ext)) return 'audio'
  if (ext === 'pdf') return 'pdf'
  if (TEXT_EXT.has(ext)) return 'text'
  return 'none'
}

type DriveIcon = ComponentType<{ className?: string }>

const ICONS: Record<ViewerKind, DriveIcon> = {
  image: Gallery,
  video: VideoPlay,
  audio: Headphone,
  pdf: DocumentText,
  text: DocumentCode,
  markdown: DocumentText,
  none: FileIcon,
}

/** The icon of a file row for its viewer kind. */
export const fileIcon = (kind: ViewerKind): DriveIcon => ICONS[kind]

/** The roles that may change what is in a drive or a folder. */
export const canEditRole = (role: string | null | undefined) => role === 'owner' || role === 'manager' || role === 'editor'

/**
 * What the UI calls the drive of an item. A drive missing from the caller's list is one they only reach through a share
 * (another member's My Drive, or a shared drive they are not in).
 */
export function driveLabel(drives: Drive[] | undefined, driveId: string): string {
  if (!drives) return 'Drive'
  const drive = drives.find((candidate) => candidate.id === driveId)
  if (!drive) return 'Shared with me'
  return drive.kind === 'personal' ? 'My Drive' : (drive.name ?? 'Shared drive')
}

/** Who owns an item. In a drive that is not in the caller's list, the person who added the item stands in for the owner. */
export function ownerName(drives: Drive[] | undefined, members: { id: string; name: string }[] | undefined, item: DriveItem): string {
  const drive = drives?.find((candidate) => candidate.id === item.drive_id)
  if (drive && drive.kind !== 'personal') return drive.name ?? 'Shared drive'
  const userId = drive ? drive.owner_user_id : item.created_by
  return members?.find((member) => member.id === userId)?.name ?? ''
}

/** `1.5 MB`: decimal units, as the server limits are. */
export function formatBytes(bytes: number): string {
  if (bytes < 1000) return `${bytes} B`
  const units = ['KB', 'MB', 'GB', 'TB']
  let value = bytes / 1000
  let unit = 0
  while (value >= 1000 && unit < units.length - 1) {
    value /= 1000
    unit += 1
  }
  return `${value >= 100 ? Math.round(value) : Math.round(value * 10) / 10} ${units[unit]}`
}

export const formatModified = (iso: string) => new Date(iso).toLocaleDateString(undefined, { month: 'short', day: 'numeric', year: 'numeric' })

/** The download link of an item: a file's bytes, or a folder as a ZIP. Same origin, so the session cookie goes along. */
export const downloadUrl = (workspaceId: string, item: { id: string; kind: string }) =>
  `/api/v1/workspaces/${workspaceId}/drive/items/${item.id}/${item.kind === 'folder' ? 'zip' : 'download'}`

/** The link of an item: a folder in its drive; a file's link opens the viewer over the file's folder. */
export const itemPath = (item: { id: string; kind: string; drive_id: string }) => (item.kind === 'folder' ? `/drive/${item.drive_id}/${item.id}` : `/drive/file/${item.id}`)

/** The search of the current page with a file open over it (`?file=<id>`), or with none (`null`). */
export function withFile(search: string, itemId: string | null): string {
  const params = new URLSearchParams(search)
  if (itemId) params.set('file', itemId)
  else params.delete('file')
  const rest = params.toString()
  return rest ? `?${rest}` : ''
}

/** The file a search opens over the page. */
export const fileFromSearch = (search: string): string | null => new URLSearchParams(search).get('file') || null
