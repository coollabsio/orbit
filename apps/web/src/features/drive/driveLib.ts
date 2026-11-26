import type { ComponentType } from 'react'
import { DocumentCode, DocumentText, Gallery, Headphone, Document as FileIcon, VideoPlay } from 'reicon-react'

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
