import { Fragment, useEffect, useState } from 'react'
import { codeLines, languageId } from '@orbit/editor/codeLanguages'
import { Spinner } from '@/components/ui/spinner'
import { codeTokenVariants } from '@/components/common/codeToken'
import { TEXT_PREVIEW_MAX, formatBytes } from '../driveLib'

export type TextPreview = { text: string; truncated: boolean }

/** Past this many characters a file is shown as plain text: the highlighter would make a very large page. */
export const HIGHLIGHT_MAX = 200_000

async function readUpTo(response: Response, max: number): Promise<Uint8Array> {
  if (!response.body) return new Uint8Array(await response.arrayBuffer()).subarray(0, max)
  const reader = response.body.getReader()
  const chunks: Uint8Array[] = []
  let size = 0
  while (size < max) {
    const { done, value } = await reader.read()
    if (done) break
    chunks.push(value)
    size += value.length
  }
  if (size >= max) await reader.cancel().catch(() => undefined)
  const bytes = new Uint8Array(Math.min(size, max))
  let offset = 0
  for (const chunk of chunks) {
    const part = chunk.subarray(0, Math.max(0, Math.min(chunk.length, max - offset)))
    bytes.set(part, offset)
    offset += part.length
  }
  return bytes
}

/**
 * The first {@link TEXT_PREVIEW_MAX} bytes of a file as text. Asks with `Range`; the server answers 206 (or 200 when it
 * ignores the range), and 416 for an empty file. Invalid UTF-8 becomes U+FFFD. A cut file loses its last, partial line.
 */
export async function fetchTextPreview(url: string, byteSize: number, signal?: AbortSignal): Promise<TextPreview> {
  const response = await fetch(url, { credentials: 'same-origin', headers: { Range: `bytes=0-${TEXT_PREVIEW_MAX - 1}` }, signal })
  if (response.status === 416) return { text: '', truncated: false }
  if (response.status !== 200 && response.status !== 206) throw new Error(`HTTP ${response.status}`)
  // Read at most 2 MB, then stop the download: a server that ignores `Range` would send the whole file.
  const bytes = await readUpTo(response, TEXT_PREVIEW_MAX)
  let total = byteSize
  const range = /\/(\d+)\s*$/.exec(response.headers.get('content-range') ?? '')
  if (range) total = Number(range[1])
  const truncated = total > bytes.length
  let text = new TextDecoder('utf-8', { fatal: false }).decode(bytes)
  if (truncated) {
    const cut = text.lastIndexOf('\n')
    // A file without a line break keeps its text; only a character cut in half at the end goes.
    text = cut < 0 ? text.replace(/\uFFFD+$/, '') : text.slice(0, cut)
  }
  return { text, truncated }
}

/** Loads {@link fetchTextPreview} for the file on view. */
export function useTextPreview(url: string, byteSize: number) {
  const [state, setState] = useState<{ url: string; value: TextPreview | 'failed' } | null>(null)
  useEffect(() => {
    const controller = new AbortController()
    fetchTextPreview(url, byteSize, controller.signal).then(
      (value) => setState({ url, value }),
      () => {
        if (!controller.signal.aborted) setState({ url, value: 'failed' })
      },
    )
    return () => controller.abort()
  }, [url, byteSize])
  return state?.url === url ? state.value : null
}

/** The page a text file shows on, over the dark backdrop. */
export const VIEWER_PAGE = 'mx-auto w-full max-w-4xl shrink-0 rounded-lg bg-background p-4 text-foreground sm:p-6'

const extensionOf = (name: string) => (name.includes('.') ? name.slice(name.lastIndexOf('.') + 1) : '')

export function TruncatedNote() {
  return (
    <p className="mt-3 text-xs text-muted-foreground">
      Preview shows the first {formatBytes(TEXT_PREVIEW_MAX)}. Download the file to see all of it.
    </p>
  )
}

/** Source text with syntax colors: the shared body of the text viewer and the raw view of a Markdown file. */
export function CodeText({ text, name }: { text: string; name: string }) {
  const lines = text.length <= HIGHLIGHT_MAX ? codeLines(text, languageId(extensionOf(name))) : null
  return (
    <pre className="min-w-0 font-mono text-[0.8125rem] leading-5 whitespace-pre-wrap text-foreground/90 [overflow-wrap:anywhere]">
      <code className="font-[inherit]">
        {lines
          ? lines.map((line, lineIndex) => (
              <Fragment key={lineIndex}>
                {lineIndex > 0 ? '\n' : null}
                {line.map((token, index) => {
                  const className = codeTokenVariants({ type: token.type })
                  return className ? (
                    <span key={index} data-token={token.type} className={className}>
                      {token.value}
                    </span>
                  ) : (
                    token.value
                  )
                })}
              </Fragment>
            ))
          : text}
      </code>
    </pre>
  )
}

export function PreviewFailed() {
  return <p className="m-auto text-sm text-white/80">The preview could not be loaded. Download the file to open it.</p>
}

export function TextViewer({ url, name, byteSize }: { url: string; name: string; byteSize: number }) {
  const preview = useTextPreview(url, byteSize)
  if (!preview) return <Spinner className="m-auto text-white/70" aria-label="Loading the preview" />
  if (preview === 'failed') return <PreviewFailed />
  return (
    <div data-viewer-page className={VIEWER_PAGE}>
      {preview.text === '' && !preview.truncated ? <p className="text-sm text-muted-foreground">This file is empty.</p> : <CodeText text={preview.text} name={name} />}
      {preview.truncated ? <TruncatedNote /> : null}
    </div>
  )
}
