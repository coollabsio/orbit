import { Link } from 'react-router'
import { renderMarkdownBlocks } from '@/lib/markdown'
import { ResultCard, asRecord, text, type RendererProps } from './shared'

const excerptLength = 600

export function DocCard({ output }: RendererProps) {
  const doc = asRecord(output)
  const markdown = text(doc.markdown)
  const excerpt = markdown.length > excerptLength ? `${markdown.slice(0, excerptLength).trimEnd()}…` : markdown
  return (
    <ResultCard>
      <Link to={`/docs/${encodeURIComponent(text(doc.id))}`} className="flex items-center gap-1.5 px-3 pt-2.5 pb-2 font-medium outline-none hover:text-primary focus-visible:text-primary">
        {text(doc.icon) ? <span>{text(doc.icon)}</span> : null}
        <span className="truncate">{text(doc.title) || 'Untitled doc'}</span>
      </Link>
      {excerpt ? <div className="border-t border-border px-3 py-2 text-xs text-muted-foreground [&_p]:my-1">{renderMarkdownBlocks(excerpt, `doc-${text(doc.id)}`)}</div> : null}
    </ResultCard>
  )
}
