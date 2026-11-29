import { useState } from 'react'
import { Button } from '@/components/ui/button'
import { Spinner } from '@/components/ui/spinner'
import { renderMarkdownBlocks } from '@/lib/markdown'
import { CodeText, HIGHLIGHT_MAX, PreviewFailed, TruncatedNote, useTextPreview, VIEWER_PAGE } from './TextViewer'

/**
 * A Markdown file, rendered or as source. `renderMarkdownBlocks` builds React elements from text (no raw HTML) and
 * only links `http(s)` URLs, with `rel="noopener noreferrer"`. Images are not loaded (a tracking pixel): they show as links.
 */
export function MarkdownViewer({ url, name, byteSize }: { url: string; name: string; byteSize: number }) {
  const [choice, setChoice] = useState<boolean | null>(null)
  const preview = useTextPreview(url, byteSize)
  if (!preview) return <Spinner className="m-auto text-white/70" aria-label="Loading the preview" />
  if (preview === 'failed') return <PreviewFailed />
  // A very large file starts as source: rendering it would make a very large page.
  const raw = choice ?? preview.text.length > HIGHLIGHT_MAX
  return (
    <div data-viewer-page className={VIEWER_PAGE}>
      <div className="mb-3 flex justify-end">
        <Button type="button" variant="outline" size="sm" aria-pressed={raw} onClick={() => setChoice(!raw)}>
          {raw ? 'Rendered' : 'Raw'}
        </Button>
      </div>
      {raw ? <CodeText text={preview.text} name={name} /> : <div data-testid="markdown-rendered" className="flex flex-col gap-2 text-sm">{renderMarkdownBlocks(preview.text, `drive-${name}`, [], { remoteImages: false })}</div>}
      {preview.truncated ? <TruncatedNote /> : null}
    </div>
  )
}
