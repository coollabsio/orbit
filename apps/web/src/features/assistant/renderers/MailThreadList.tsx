import { Link } from 'react-router'
import { mailThreadPath } from '@/features/mail/mailLib'
import { relativeTime } from '@/lib/format'
import { senderName } from '@orbit/assistant'
import { Capped, Empty, ResultCard, itemsOf, text, type RendererProps, type Row } from './shared'

/** The first sender of a thread, or the sender of one message: their name, else their address. */
export function senderOf(message: Row): string {
  return senderName(message.from)
}

export function MailThreadList({ output }: RendererProps) {
  const threads = itemsOf(output)
  return (
    <ResultCard title={threads.length === 1 ? '1 thread' : `${threads.length} threads`}>
      {threads.length ? (
        <Capped
          items={threads}
          render={(thread) => (
            <Link to={mailThreadPath({ kind: 'folder', folder: 'inbox' }, text(thread.id))} className="block px-3 py-1.5 outline-none hover:bg-muted/60 focus-visible:bg-muted/60">
              <span className="flex min-w-0 items-center gap-2">
                {thread.unread ? <span aria-label="Unread" className="size-1.5 shrink-0 rounded-full bg-primary" /> : null}
                <span className="min-w-0 flex-1 truncate font-medium">{senderOf(thread)}</span>
                {text(thread.last_message_at) ? <span className="shrink-0 text-xs text-muted-foreground">{relativeTime(text(thread.last_message_at))}</span> : null}
              </span>
              <span className="block truncate">{text(thread.subject) || '(no subject)'}</span>
              {text(thread.snippet) ? <span className="block truncate text-xs text-muted-foreground">{text(thread.snippet)}</span> : null}
            </Link>
          )}
        />
      ) : (
        <Empty>No mail matches.</Empty>
      )}
    </ResultCard>
  )
}
