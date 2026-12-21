import { Link } from 'react-router'
import { relativeTime } from '@/lib/format'
import { Capped, Empty, ResultCard, itemsOf, rowClass, text, type RendererProps } from './shared'

export function DocList({ output }: RendererProps) {
  const docs = itemsOf(output)
  return (
    <ResultCard title={docs.length === 1 ? '1 doc' : `${docs.length} docs`}>
      {docs.length ? (
        <Capped
          items={docs}
          render={(doc) => (
            <Link to={`/docs/${encodeURIComponent(text(doc.id))}`} className={`${rowClass} outline-none hover:bg-muted/60 focus-visible:bg-muted/60`}>
              {text(doc.icon) ? <span className="shrink-0">{text(doc.icon)}</span> : null}
              <span className="min-w-0 flex-1 truncate">{text(doc.title) || 'Untitled doc'}</span>
              {text(doc.updated_at) ? <span className="shrink-0 text-xs text-muted-foreground">{relativeTime(text(doc.updated_at))}</span> : null}
            </Link>
          )}
        />
      ) : (
        <Empty>No docs match.</Empty>
      )}
    </ResultCard>
  )
}
