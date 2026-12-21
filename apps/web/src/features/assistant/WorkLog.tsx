import { useEffect, useState, type ReactNode } from 'react'
import type { UIMessage } from 'ai'
import { ArrowRight2, Danger, Edit2, MagicStar, Search, Slash } from 'reicon-react'
import { elapsedText, runStarted, toolInfo, type MessageLayout, type WorkStep } from '@orbit/assistant'
import { renderMarkdownBlocks } from '@/lib/markdown'
import { cn } from 'cn'
import { renderers } from './renderers'

// When the panel first saw each running message: the clock of its header survives a remount (a scroll, a new chat).
const started = new Map<string, number>()

/** Time since the run started (the server's clock when the message says it, else when the panel first saw it), while
 * it runs; null after. */
function useElapsed(id: string, running: boolean, since: number | null): string | null {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    if (!running) {
      started.delete(id)
      return
    }
    if (!started.has(id)) started.set(id, Date.now())
    const timer = window.setInterval(() => setNow(Date.now()), 1000)
    return () => window.clearInterval(timer)
  }, [id, running])
  if (!running) return null
  return elapsedText(now - (since ?? started.get(id) ?? now))
}

function StepIcon({ step }: { step: WorkStep }) {
  const className = 'size-3.5'
  if (step.outcome === 'working') return <span aria-hidden data-running className="assistant-work-dot size-1.5 rounded-full bg-current" />
  if (step.outcome === 'failed') return <Danger aria-hidden className={cn(className, 'text-destructive')} />
  if (step.outcome === 'denied') return <Slash aria-hidden className={className} />
  if (step.kind === 'read') return <Search aria-hidden className={className} />
  if (step.kind === 'write') return <Edit2 aria-hidden className={className} />
  return <MagicStar aria-hidden className={className} />
}

/** What a step opens to: the card of a read, or the call as the model sent it and what came back. */
function StepDetail({ step, part }: { step: WorkStep; part: UIMessage['parts'][number] }) {
  const info = toolInfo(part)
  const call = part as { input?: unknown; output?: unknown; errorText?: string }
  const View = info?.renders ? renderers[info.renders] : undefined
  if (View && step.outcome === 'done' && step.kind === 'read') return <View name={step.name} input={call.input} output={call.output} />
  return (
    <pre className="max-h-60 overflow-auto rounded-md bg-muted/60 p-2 font-mono text-[11px] leading-relaxed whitespace-pre-wrap text-foreground">
      {JSON.stringify({ input: call.input, ...(call.output !== undefined ? { output: call.output } : {}), ...(call.errorText ? { error: call.errorText } : {}) }, null, 2)}
    </pre>
  )
}

function StepRow({ step, part }: { step: WorkStep; part: UIMessage['parts'][number] }) {
  const [open, setOpen] = useState(false)
  const done = step.outcome !== 'working'
  return (
    <li data-work-item className="relative min-w-0">
      <button
        type="button"
        aria-expanded={done ? open : undefined}
        disabled={!done}
        onClick={() => setOpen((o) => !o)}
        className="group flex w-full min-w-0 items-center gap-2 rounded-md py-1 text-left outline-none enabled:hover:text-foreground focus-visible:text-foreground"
      >
        <span className="relative z-10 grid size-4 shrink-0 place-items-center bg-background">
          <StepIcon step={step} />
        </span>
        <span className={cn('shrink-0', step.outcome === 'failed' && 'text-destructive', step.outcome === 'working' && 'assistant-shimmer')}>{step.label}</span>
        {step.detail ? <span className="min-w-0 truncate text-muted-foreground/70">{step.detail}</span> : null}
      </button>
      {open ? (
        <div data-work-detail className="mt-1 mb-1.5 ml-6 min-w-0">
          <StepDetail step={step} part={part} />
        </div>
      ) : null}
    </li>
  )
}

/**
 * The work of a run, above its answer: one line that says what the run does now (live, with its clock) or what it
 * did, and opens to every step in order, with the notes the model wrote between them. A step opens to what it found.
 */
export function WorkLog({ message, layout }: { message: UIMessage; layout: MessageLayout }) {
  const [open, setOpen] = useState(false)
  // a stalled run moves no more: no clock, no shimmer
  const running = layout.status === 'running' && !layout.stalled
  const waiting = layout.status === 'awaiting_approval' || layout.status === 'awaiting_input'
  const clock = useElapsed(message.id, running, runStarted(message))
  const items: ReactNode[] = layout.work.map((item) =>
    item.type === 'note' ? (
      <li key={`n${item.index}`} data-work-item className="min-w-0 py-1 pl-6 text-xs leading-relaxed text-muted-foreground [&_p]:my-0.5">
        {renderMarkdownBlocks(item.text, `${message.id}-note-${item.index}`)}
      </li>
    ) : (
      <StepRow key={item.toolCallId} step={item} part={message.parts[item.index]} />
    ),
  )
  return (
    <div data-assistant-work className="min-w-0 text-[0.8125rem] text-muted-foreground">
      <button
        type="button"
        aria-expanded={layout.work.length ? open : undefined}
        disabled={!layout.work.length}
        onClick={() => setOpen((o) => !o)}
        className="assistant-press flex max-w-full min-w-0 items-center gap-2 rounded-md py-0.5 text-left outline-none enabled:hover:text-foreground focus-visible:text-foreground"
      >
        <span className="grid size-4 shrink-0 place-items-center">
          {running ? (
            <span aria-hidden data-running className="assistant-work-dot size-1.5 rounded-full bg-current" />
          ) : layout.work.length ? (
            <ArrowRight2 aria-hidden data-open={open || undefined} className="assistant-chevron size-3.5" />
          ) : null}
        </span>
        <span
          key={layout.summary}
          data-work-label
          className={cn('min-w-0 truncate', running && 'assistant-shimmer', waiting && 'font-medium text-primary', (layout.status === 'failed' || layout.stalled) && 'text-destructive')}
        >
          {layout.summary}
          {running ? '…' : null}
        </span>
        {running && layout.steps ? <span className="shrink-0 text-muted-foreground/70">{layout.steps} {layout.steps === 1 ? 'step' : 'steps'}</span> : null}
        {!running && layout.failed ? <span className="shrink-0 text-destructive">{layout.failed} failed</span> : null}
        {clock ? <span className="shrink-0 text-muted-foreground/70 tabular-nums">{clock}</span> : null}
      </button>
      {open ? (
        <ol aria-label="What the assistant did" data-work-list className="relative mt-1 flex min-w-0 flex-col before:absolute before:top-2 before:bottom-2 before:left-[7.5px] before:w-px before:bg-border">
          {items}
        </ol>
      ) : null}
    </div>
  )
}
