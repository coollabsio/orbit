import { useEffect } from 'react'
import { Headphones, Microphone2, MicrophoneSlash, Minimize, Monitor, PhoneHangup, Video, VideoSlash } from 'reicon-react'
import { cn } from 'cn'
import { Tip } from '@/components/common/Tip'
import { UserAvatar } from '@/components/common/UserAvatar'
import { useChatContext } from '@/features/chat/api/chatContext'
import { useConversations } from '@/features/chat/api/queries'
import { conversationTitle, useChatPeople } from '@/features/chat/components/messages/people'
import type { CallParticipant } from '@orbit/calls/types'
import type { SessionSnapshot } from '@orbit/calls/session'
import { callActions, leaveCall, setExpanded, useCallStore } from '../store'
import { MediaVideo } from './MediaVideo'
import { SignalBars } from './SignalBars'

/** The expanded call: a grid of tiles, or a screen share large with the people beside it. Esc goes back. */
export function CallView() {
  const active = useCallStore((store) => store.active)
  const expanded = useCallStore((store) => store.expanded)
  const people = useChatPeople()
  const { currentUserId } = useChatContext()
  const conversations = useConversations().data
  useEffect(() => {
    if (!expanded) return
    const onKey = (event: KeyboardEvent) => event.key === 'Escape' && setExpanded(false)
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [expanded])
  if (!expanded || !active || active.state === 'ended') return null
  const participants = active.call?.participants ?? []
  const conversation = conversations?.find((entry) => entry.id === active.conversationId)
  const title = conversation ? conversationTitle(conversation, people, currentUserId) : 'Call'
  const sharer = participants.find((participant) => (participant.id === active.participantId ? active.local.screenStream : participant.screen && active.remote[participant.id]?.screen))
  const screen = sharer ? (sharer.id === active.participantId ? active.local.screenStream : active.remote[sharer.id]?.screen) : null

  return (
    <div role="dialog" aria-label="Call" className="fixed inset-0 z-50 flex flex-col gap-3 bg-neutral-950 p-3 text-white duration-200 animate-in fade-in motion-reduce:animate-none">
      <header className="flex items-center gap-2 text-sm font-semibold">
        <span className="truncate">{title}</span>
        <span className="ml-auto inline-flex items-center gap-1.5 text-xs font-normal text-white/70">
          <SignalBars level={active.level} route={active.call?.route === 'sfu' ? 'Relay' : 'P2P'} />
          {active.level === 'good' ? 'Good' : active.level === 'weak' ? 'Weak' : 'Bad'} · {active.call?.route === 'sfu' ? 'Relay' : 'P2P'}
        </span>
        <Tip label="Back to the app (Esc)">
          <button type="button" aria-label="Back to the app" className="flex size-8 items-center justify-center rounded-md hover:bg-white/10" onClick={() => setExpanded(false)}>
            <Minimize className="size-4" />
          </button>
        </Tip>
      </header>

      {screen && sharer ? (
        <div className="grid min-h-0 flex-1 grid-cols-[1fr_220px] gap-3 max-md:grid-cols-1">
          <div className="relative min-h-0 overflow-hidden rounded-xl bg-black">
            <MediaVideo stream={screen} fit="contain" />
            <span className="absolute bottom-2 left-2 rounded bg-black/60 px-2 py-0.5 text-xs">{`${people.byId.get(sharer.user_id)?.name ?? 'Someone'}'s screen`}</span>
          </div>
          <div className="flex min-h-0 flex-col gap-3 overflow-y-auto max-md:flex-row">
            {participants.map((participant) => (
              <Tile key={participant.id} participant={participant} active={active} name={people.byId.get(participant.user_id)?.name ?? 'Unknown'} user={people.byId.get(participant.user_id)} />
            ))}
          </div>
        </div>
      ) : (
        <div
          className="grid min-h-0 flex-1 gap-3"
          style={{ gridTemplateColumns: `repeat(${participants.length <= 1 ? 1 : participants.length <= 4 ? 2 : 3}, minmax(0, 1fr))` }}
        >
          {participants.map((participant) => (
            <Tile key={participant.id} participant={participant} active={active} name={people.byId.get(participant.user_id)?.name ?? 'Unknown'} user={people.byId.get(participant.user_id)} />
          ))}
        </div>
      )}

      <footer className="flex justify-center gap-2">
        <BigButton label={active.local.muted ? 'Unmute' : 'Mute'} on={active.local.muted} warn onClick={callActions.toggleMute}>
          {active.local.muted ? <MicrophoneSlash /> : <Microphone2 />}
        </BigButton>
        <BigButton label={active.local.deafened ? 'Undeafen' : 'Deafen'} on={active.local.deafened} warn onClick={callActions.toggleDeafen}>
          <Headphones />
        </BigButton>
        <BigButton label={active.local.camera ? 'Turn camera off' : 'Turn camera on'} on={active.local.camera} onClick={callActions.toggleCamera}>
          {active.local.camera ? <Video /> : <VideoSlash />}
        </BigButton>
        <BigButton label={active.local.screen ? 'Stop sharing' : 'Share screen'} on={active.local.screen} onClick={() => callActions.toggleScreen()}>
          <Monitor />
        </BigButton>
        <Tip label="Leave call">
          <button type="button" aria-label="Leave call" className="flex h-11 w-16 items-center justify-center rounded-xl bg-red-500 transition-[background-color,scale] duration-120 hover:bg-red-600 active:scale-95 [&_svg]:size-5" onClick={() => void leaveCall()}>
            <PhoneHangup />
          </button>
        </Tip>
      </footer>
    </div>
  )
}

function Tile({ participant, active, name, user }: { participant: CallParticipant; active: SessionSnapshot; name: string; user: Parameters<typeof UserAvatar>[0]['user'] }) {
  const self = participant.id === active.participantId
  const camera = self ? active.local.cameraStream : participant.camera ? (active.remote[participant.id]?.main ?? null) : null
  const speaking = active.speaking.includes(participant.id)
  const level = active.levels[participant.id]
  return (
    <div className={cn('relative flex min-h-24 items-center justify-center overflow-hidden rounded-xl bg-neutral-800 transition-shadow duration-150', speaking && 'ring-2 ring-emerald-500')}>
      {camera && camera.getVideoTracks().length > 0 ? <MediaVideo stream={camera} mirror={self} /> : <UserAvatar user={user} size={64} />}
      <span className="absolute bottom-2 left-2 inline-flex items-center gap-1 rounded bg-black/60 px-2 py-0.5 text-xs">
        {participant.muted ? <MicrophoneSlash className="size-3 text-red-400" /> : null}
        {self ? `${name} (you)` : name}
      </span>
      {level && !self ? <SignalBars level={level} sample={active.stats[participant.id]} className="absolute top-2 right-2" /> : null}
    </div>
  )
}

function BigButton({ label, on, warn, onClick, children }: { label: string; on?: boolean; warn?: boolean; onClick: () => void; children: React.ReactNode }) {
  return (
    <Tip label={label}>
      <button
        type="button"
        aria-label={label}
        aria-pressed={on}
        onClick={onClick}
        className={cn(
          'flex size-11 items-center justify-center rounded-xl transition-[background-color,scale] duration-120 active:scale-95 [&_svg]:size-5',
          on ? (warn ? 'bg-red-500/25 text-red-300' : 'bg-primary/30 text-white') : 'bg-white/10 hover:bg-white/15',
        )}
      >
        {children}
      </button>
    </Tip>
  )
}
