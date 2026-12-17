import { useState } from 'react'
import type { UIMessage } from 'ai'
import { isToolPart, runStatus, runTrace, toolName } from '@orbit/assistant'
import { cn } from 'cn'
import { ToolChip } from './renderers'

/**
 * The run's trace: one line of what the assistant did, step by step, on a thin track. The track glows while the
 * run works; the last step takes the accent while the run waits on the person. Pressing it lists every call.
 */
export function RunTrace({ message }: { message: UIMessage }) {
  const [open, setOpen] = useState(false)
  const segments = runTrace(message)
  const status = runStatus(message)
  const calls = message.parts.filter(isToolPart)
  if (!segments.length) return null
  const running = status === 'running'
  const waiting = status === 'awaiting_approval' || status === 'awaiting_input'
  return (
    <div className="min-w-0">
      <button
        type="button"
        aria-expanded={calls.length ? open : undefined}
        disabled={!calls.length}
        onClick={() => setOpen((o) => !o)}
        className="group flex max-w-full min-w-0 items-center gap-2 text-left text-xs text-muted-foreground outline-none enabled:hover:text-foreground focus-visible:text-foreground"
      >
        <span aria-hidden data-running={running || undefined} className="assistant-trace-dot size-1.5 shrink-0 rounded-full bg-current" />
        <ol aria-label="What the assistant did" className="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-0.5">
          {segments.map((segment, i) => (
            <li
              key={i}
              className={cn(
                'flex items-center gap-1.5',
                i === segments.length - 1 && waiting && 'font-medium text-primary',
                i === segments.length - 1 && status === 'failed' && 'text-destructive',
              )}
            >
              {i > 0 ? <span aria-hidden className="h-px w-2.5 bg-border" /> : null}
              {segment}
            </li>
          ))}
        </ol>
      </button>
      {open ? (
        <div className="mt-1.5 ml-[3px] flex flex-col gap-0.5 border-l border-border pl-3">
          {calls.map((part) => (
            <ToolChip
              key={part.toolCallId}
              name={toolName(part)!}
              state={part.state}
              input={part.input}
              output={part.output}
              errorText={(part as { errorText?: string }).errorText}
            />
          ))}
        </div>
      ) : null}
    </div>
  )
}
