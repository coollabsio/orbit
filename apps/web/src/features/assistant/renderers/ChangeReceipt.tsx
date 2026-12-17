import { Link } from 'react-router'
import { TickCircle } from 'reicon-react'
import { doneTitle } from '@orbit/assistant'
import { taskLink } from './TaskList'
import { asRecord, text, type RendererProps } from './shared'

/** Where the changed entity lives, when the output names one. */
function changedLink(name: string, output: unknown): { to: string; label: string } | null {
  const record = asRecord(output)
  if (!text(record.id)) return null
  if (text(record.identifier)) return { to: taskLink(record), label: `${text(record.identifier)} ${text(record.title)}`.trim() }
  if (name.endsWith('_doc') || name.endsWith('_page')) return { to: `/docs/${encodeURIComponent(text(record.id))}`, label: text(record.title) || 'Untitled doc' }
  return null
}

/** One line for a write that ran: what was done and the thing it changed. */
export function ChangeReceipt({ name, output }: RendererProps) {
  const link = changedLink(name, output)
  return (
    <div data-assistant-card className="flex min-w-0 items-center gap-2 rounded-lg border border-border bg-card px-3 py-2 text-[13px]">
      <TickCircle aria-hidden className="size-4 shrink-0 text-primary" />
      <span className="shrink-0">{doneTitle(name)}</span>
      {link ? (
        <Link to={link.to} className="min-w-0 truncate text-muted-foreground outline-none hover:text-primary focus-visible:text-primary">
          {link.label}
        </Link>
      ) : null}
    </div>
  )
}
