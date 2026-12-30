import { Call, CallSlash } from 'reicon-react'
import { callRowText } from '@orbit/calls/state'
import type { CallSummary } from '@orbit/calls/types'
import { cn } from 'cn'
import { useCallsEnabled } from '../enabled'
import { joinCall, joinOrToast, useCallStore } from '../store'
import { LiveWave } from './LiveWave'

/** The chat row of a call: "Ada started a call · Join" while it is open, then how it went. */
export function CallRow({ conversationId, summary, author, time }: { conversationId: string; summary: CallSummary; author: string; time: React.ReactNode }) {
  const { text, live } = callRowText(summary)
  const here = useCallStore((store) => store.active?.callId === summary.call_id)
  const enabled = useCallsEnabled()
  return (
    <div
      role="listitem"
      data-slot="call-message"
      className={cn(
        'mx-4 my-1 flex items-center gap-2 rounded-lg border px-3 py-2 text-sm',
        live ? 'border-emerald-500/25 bg-emerald-500/8' : 'border-border bg-muted/30 text-muted-foreground',
      )}
    >
      {live ? <LiveWave /> : summary.missed ? <CallSlash className="size-4 text-red-500" /> : <Call className="size-4" />}
      <span className="min-w-0 truncate">
        {live || summary.missed ? <span className="font-medium text-foreground">{author} </span> : null}
        {summary.missed ? <span className="text-foreground/80">· </span> : null}
        {text}
      </span>
      {time}
      {live && !here && enabled ? (
        <button
          type="button"
          className="ml-auto rounded-md bg-emerald-500 px-2.5 py-1 text-xs font-semibold text-emerald-950 transition-colors hover:bg-emerald-400"
          onClick={() => joinOrToast(joinCall(conversationId, { video: false }))}
        >
          Join
        </button>
      ) : null}
    </div>
  )
}
