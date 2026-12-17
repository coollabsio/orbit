import { useState } from 'react'
import { ArrowRight2 } from 'reicon-react'
import { actionTitle, doneTitle } from '@orbit/assistant'
import { cn } from 'cn'

/** A call with no view of its own: one line that opens to its input and output. */
export function ToolChip({ name, state, input, output, errorText }: { name: string; state: string; input: unknown; output?: unknown; errorText?: string }) {
  const [open, setOpen] = useState(false)
  const label =
    state === 'output-available' ? doneTitle(name) : state === 'output-error' ? `Could not ${actionTitle(name).toLowerCase()}` : state === 'output-denied' ? `Denied: ${actionTitle(name).toLowerCase()}` : `${actionTitle(name)}…`
  return (
    <div className="min-w-0 text-xs text-muted-foreground">
      <button
        type="button"
        aria-expanded={open}
        className="flex max-w-full items-center gap-1 rounded-md py-0.5 outline-none hover:text-foreground focus-visible:text-foreground"
        onClick={() => setOpen((o) => !o)}
      >
        <ArrowRight2 aria-hidden className={cn('size-3 shrink-0', open && 'rotate-90')} />
        <span className={cn('truncate', state === 'output-error' && 'text-destructive')}>{label}</span>
      </button>
      {open ? (
        <pre className="mt-1 max-h-60 overflow-auto rounded-md bg-muted/60 p-2 font-mono text-[11px] leading-relaxed whitespace-pre-wrap text-foreground">
          {JSON.stringify({ input, ...(output !== undefined ? { output } : {}), ...(errorText ? { error: errorText } : {}) }, null, 2)}
        </pre>
      ) : null}
    </div>
  )
}
