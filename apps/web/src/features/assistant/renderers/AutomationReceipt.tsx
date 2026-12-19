import { Link } from 'react-router'
import { Timer } from 'reicon-react'
import { doneTitle, runAt } from '@orbit/assistant'
import { asRecord, text, type RendererProps } from './shared'

/** An automation the assistant made or changed: its name, when it runs in words, its next run, and the page where the
 *  member manages automations. */
export function AutomationReceipt({ name, output }: RendererProps) {
  const automation = asRecord(output)
  const next = typeof automation.next_run_at === 'number' ? automation.next_run_at : null
  const zone = text(automation.timezone) || 'UTC'
  return (
    <div data-assistant-card className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 rounded-lg border border-border bg-card px-3 py-2 text-[13px]">
      <Timer aria-hidden className="size-4 shrink-0 text-primary" />
      <span className="shrink-0">{doneTitle(name)}</span>
      <Link to="/profile/assistant" className="shrink-0 text-xs text-muted-foreground outline-none hover:text-primary focus-visible:text-primary">
        Manage automations
      </Link>
      <div className="flex basis-full flex-col gap-0.5">
        <span className="font-medium break-words">{text(automation.name)}</span>
        <span className="text-muted-foreground">{text(automation.schedule_text)}</span>
        <span className="text-xs text-muted-foreground/70 tabular-nums">
          {automation.enabled === false || next === null ? 'Paused' : `Next run ${runAt(next, zone)}`}
        </span>
      </div>
    </div>
  )
}
