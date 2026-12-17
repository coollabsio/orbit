import { renderMarkdownBlocks } from '@/lib/markdown'
import { relativeTime } from '@/lib/format'
import { PersonRef } from '../refs'
import { Capped, ResultCard, asRecord, itemsOf, text, type RendererProps, type Row } from './shared'

function Comment({ comment }: { comment: Row }) {
  const author = text(comment.author_id) || text(asRecord(comment.author).id)
  return (
    <div className="px-3 py-2">
      <div className="flex items-center gap-2 text-xs">
        {author ? <PersonRef id={author} /> : null}
        {text(comment.created_at) ? <span className="ml-auto text-muted-foreground">{relativeTime(text(comment.created_at))}</span> : null}
      </div>
      <div className="mt-1 text-xs [&_p]:my-1">{renderMarkdownBlocks(text(comment.body), `comment-${text(comment.id)}`)}</div>
    </div>
  )
}

/** One comment, or a task's comments. */
export function CommentCard({ output }: RendererProps) {
  const many = itemsOf(output)
  if (many.length) return <ResultCard title={`${many.length} comments`}><Capped items={many} limit={4} render={(c) => <Comment comment={c} />} /></ResultCard>
  return <ResultCard><Comment comment={asRecord(output)} /></ResultCard>
}
