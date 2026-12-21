import { Link } from 'react-router'
import { mailThreadPath } from '@/features/mail/mailLib'
import { relativeTime } from '@/lib/format'
import { senderOf } from './MailThreadList'
import { Capped, ResultCard, asRecord, asRows, text, type RendererProps } from './shared'

const bodyLength = 400

export function MailThread({ output }: RendererProps) {
  const result = asRecord(output)
  const thread = asRecord(result.thread)
  const messages = asRows(result.messages)
  return (
    <ResultCard>
      <Link to={mailThreadPath({ kind: 'folder', folder: 'inbox' }, text(thread.id))} className="block truncate px-3 pt-2.5 pb-2 font-medium outline-none hover:text-primary focus-visible:text-primary">
        {text(thread.subject) || '(no subject)'}
      </Link>
      <div className="border-t border-border">
        <Capped
          items={messages}
          limit={3}
          render={(message) => {
            const body = text(message.body_text)
            return (
              <div className="px-3 py-2">
                <div className="flex items-center gap-2 text-xs">
                  <span className="min-w-0 flex-1 truncate font-medium">{senderOf(message)}</span>
                  {text(message.received_at) ? <span className="shrink-0 text-muted-foreground">{relativeTime(text(message.received_at))}</span> : null}
                </div>
                <p className="mt-1 line-clamp-4 text-xs whitespace-pre-line text-muted-foreground">{body.length > bodyLength ? `${body.slice(0, bodyLength)}…` : body}</p>
              </div>
            )
          }}
        />
      </div>
    </ResultCard>
  )
}
