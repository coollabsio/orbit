/** The pure parts of the text preview (the first 2 MB of a file, fetched with `Range`). */
import { TEXT_PREVIEW_MAX } from './driveLib'

/** The `Range` header of the preview request. */
export const TEXT_PREVIEW_RANGE = `bytes=0-${TEXT_PREVIEW_MAX - 1}`

/** The whole file size: the total of `Content-Range: bytes 0-1999999/5000000`, else `fallback` (the item's size). */
export function previewTotal(contentRange: string | null | undefined, fallback: number): number {
  const match = /\/(\d+)\s*$/.exec(contentRange ?? '')
  return match ? Number(match[1]) : fallback
}

/** The preview shows only part of the file. */
export const isTruncated = (total: number) => total > TEXT_PREVIEW_MAX

/**
 * The text of a cut preview: it loses its last, partial line. A file without a line break keeps its text, and only a
 * character cut in half at the end (U+FFFD) goes. An uncut file is shown whole.
 */
export function cutPreview(text: string, truncated: boolean): string {
  if (!truncated) return text
  const cut = text.lastIndexOf('\n')
  return cut < 0 ? text.replace(/�+$/, '') : text.slice(0, cut)
}

/** The status codes that carry a preview: 416 is an empty file. */
export type PreviewStatus = 'ok' | 'empty' | 'failed'
export const previewStatus = (status: number): PreviewStatus => (status === 200 || status === 206 ? 'ok' : status === 416 ? 'empty' : 'failed')
