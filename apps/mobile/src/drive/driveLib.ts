/**
 * The pure helpers of the Drive screens. `viewerKind` is a copy of the web's (`features/drive/driveLib.ts`): both must
 * pick the same viewer for a file. The tests of both hold the same table.
 */

/** A file the user picked for Drive: the original (no resizing, no re-encoding), still on disk at `uri`. */
export interface DrivePickedFile {
  name: string
  mimeType: string
  uri: string
  size?: number
  /** Milliseconds, when the picker knows it (the document picker does). */
  lastModified?: number
}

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
 * downloaded, never rendered. An unknown media type falls back to the file extension.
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

/** The roles that may change what is in a drive or a folder. */
export const canEditRole = (role: string | null | undefined) => role === 'owner' || role === 'manager' || role === 'editor'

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

/** The API path of an item's bytes (a file) or ZIP (a folder). Fetch it with the bearer token; never put the token in the URL. */
export const downloadPath = (workspaceId: string, item: { id: string; kind: string }) =>
  `/api/v1/workspaces/${workspaceId}/drive/items/${item.id}/${item.kind === 'folder' ? 'zip' : 'download'}`
