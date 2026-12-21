import { useState } from 'react'
import { Link } from 'react-router'
import { Button } from '@/components/ui/button'
import { TickCircle } from 'reicon-react'
import { doneTitle } from '@orbit/assistant'
import { taskLink } from './TaskList'
import { asRecord, text, type RendererProps, type UndoState } from './shared'

/** Where the changed entity lives, when the output names one. */
function changedLink(name: string, output: unknown): { to: string; label: string } | null {
  const record = asRecord(output)
  if (!text(record.id)) return null
  if (text(record.identifier)) return { to: taskLink(record), label: `${text(record.identifier)} ${text(record.title)}`.trim() }
  if (name.endsWith('_doc') || name.endsWith('_page')) return { to: `/docs/${encodeURIComponent(text(record.id))}`, label: text(record.title) || 'Untitled doc' }
  return null
}

/** Undo for a write: the button, then "Undone"; a refusal says why and keeps the button. */
export function UndoControl({ undo }: { undo: UndoState }) {
  const [state, setState] = useState<'idle' | 'busy' | 'done'>(undo.undone ? 'done' : 'idle')
  const [error, setError] = useState<string | null>(null)
  if (state === 'done' || undo.undone) return <span className="ml-auto shrink-0 text-xs text-muted-foreground">Undone</span>
  const run = async () => {
    setState('busy')
    setError(null)
    try {
      await undo.run()
      setState('done')
    } catch (err) {
      setError(err instanceof Error && err.message ? err.message : 'Could not undo. Try again.')
      setState('idle')
    }
  }
  return (
    <>
      <Button type="button" variant="ghost" size="xs" className="ml-auto shrink-0" disabled={state === 'busy'} onClick={() => void run()}>
        Undo
      </Button>
      {error ? (
        <p role="alert" className="basis-full text-xs text-destructive">
          {error}
        </p>
      ) : null}
    </>
  )
}

/** One line for a write that ran: what was done, the thing it changed, and Undo when the server can take it back. */
export function ChangeReceipt({ name, output, undo }: RendererProps) {
  const link = changedLink(name, output)
  return (
    <div data-assistant-card className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 rounded-lg border border-border bg-card px-3 py-2 text-[13px]">
      <TickCircle aria-hidden className="size-4 shrink-0 text-primary" />
      <span className="shrink-0">{doneTitle(name)}</span>
      {link ? (
        <Link to={link.to} className="min-w-0 flex-1 truncate text-muted-foreground outline-none hover:text-primary focus-visible:text-primary">
          {link.label}
        </Link>
      ) : null}
      {undo ? <UndoControl undo={undo} /> : null}
    </div>
  )
}
