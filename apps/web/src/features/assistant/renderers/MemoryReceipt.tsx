import { Link } from 'react-router'
import { MagicStar } from 'reicon-react'
import { doneTitle } from '@orbit/assistant'
import { UndoControl } from './ChangeReceipt'
import { asRecord, text, type RendererProps } from './shared'

/** A memory the assistant saved, changed or forgot: the fact itself, Undo, and the page where the member manages memories. */
export function MemoryReceipt({ name, output, undo }: RendererProps) {
  const content = text(asRecord(output).content)
  return (
    <div data-assistant-card className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 rounded-lg border border-border bg-card px-3 py-2 text-[13px]">
      <MagicStar aria-hidden className="size-4 shrink-0 text-primary" />
      <span className="shrink-0">{doneTitle(name)}</span>
      <Link to="/profile/assistant" className="shrink-0 text-xs text-muted-foreground outline-none hover:text-primary focus-visible:text-primary">
        Manage memories
      </Link>
      {undo ? <UndoControl undo={undo} /> : null}
      {content ? <p className={`basis-full break-words text-muted-foreground ${name === 'forget' ? 'line-through' : ''}`}>{content}</p> : null}
    </div>
  )
}
