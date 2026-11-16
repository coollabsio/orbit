import { useEffect } from 'react'
import { UserAvatar } from '@/components/common/UserAvatar'
import { useChatPeople } from '@/features/chat/components/messages/people'
import { acceptRing, declineRing, useCallStore } from '../store'

/** An incoming DM call, at the top right of the screen. Esc declines. */
export function RingCard({ decline }: { decline: (callId: string) => Promise<void> }) {
  const ringing = useCallStore((store) => store.calls.ringing)
  const inCall = useCallStore((store) => store.active !== null)
  const people = useChatPeople()
  const first = Object.values(ringing)[0]
  useEffect(() => {
    if (!first) return
    const onKey = (event: KeyboardEvent) => event.key === 'Escape' && void declineRing(first.call.id, decline)
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [first, decline])
  if (!first) return null
  const caller = people.byId.get(first.from)
  const others = first.call.invites.length
  const answer = (video: boolean) => void acceptRing(first.call.id, { video }).catch((error) => console.warn('[calls] join failed', error))
  return (
    <div
      role="alertdialog"
      aria-label={`${caller?.name ?? 'Someone'} is calling`}
      className="fixed top-3 right-3 z-60 w-72 rounded-2xl border border-white/10 bg-popover p-3.5 text-popover-foreground shadow-2xl duration-200 animate-in fade-in slide-in-from-top-2 motion-reduce:animate-none"
    >
      <div className="flex items-center gap-3">
        <span className="rounded-full motion-safe:animate-call-ring">
          <UserAvatar user={caller} size={40} />
        </span>
        <div className="min-w-0">
          <div className="truncate text-sm font-semibold">{caller?.name ?? 'Someone'}</div>
          <div className="text-xs text-muted-foreground">{others > 1 ? `is calling you and ${others - 1} others…` : 'is calling you…'}</div>
        </div>
      </div>
      {inCall ? <p className="mt-2 text-xs text-muted-foreground">Answering leaves your current call.</p> : null}
      <div className="mt-3 grid grid-cols-3 gap-2 text-xs font-semibold">
        <button type="button" className="rounded-lg bg-red-500/15 py-2 text-red-500 transition-colors hover:bg-red-500/25" onClick={() => void declineRing(first.call.id, decline)}>
          Decline
        </button>
        <button type="button" className="rounded-lg bg-muted py-2 transition-colors hover:bg-muted/70" onClick={() => answer(true)}>
          Video
        </button>
        <button type="button" className="rounded-lg bg-emerald-500 py-2 text-emerald-950 transition-colors hover:bg-emerald-400" onClick={() => answer(false)}>
          Audio
        </button>
      </div>
    </div>
  )
}
