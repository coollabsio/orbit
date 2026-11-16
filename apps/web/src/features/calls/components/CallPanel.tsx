import { useEffect, useState } from 'react'
import { Headphones, Maximize4, Microphone2, MicrophoneSlash, Monitor, PhoneHangup, Screenmirroring, Video, VideoSlash } from 'reicon-react'
import { cn } from 'cn'
import { Tip } from '@/components/common/Tip'
import { UserAvatar } from '@/components/common/UserAvatar'
import { useChatContext } from '@/features/chat/api/chatContext'
import { useConversations } from '@/features/chat/api/queries'
import { conversationTitle, useChatPeople } from '@/features/chat/components/messages/people'
import { callActions, leaveCall, setExpanded, useCallStore } from '../store'
import { pickPreview } from '../preview'
import { MediaVideo } from './MediaVideo'
import { SignalBars } from './SignalBars'
import { canPopOut, popOut } from './popOut'

/**
 * The call of this tab, at the bottom of the sidebar on every page, like Discord's "Voice Connected". It is small
 * for a voice call and grows to show a 16:9 preview when someone shares a screen or turns a camera on.
 */
export function CallPanel({ collapsed }: { collapsed?: boolean }) {
  const active = useCallStore((store) => store.active)
  const people = useChatPeople()
  const { currentUserId } = useChatContext()
  const conversations = useConversations().data
  const elapsed = useElapsed(active?.call?.started_at ?? null)
  if (!active || active.state === 'ended') return null
  const call = active.call
  const conversation = conversations?.find((entry) => entry.id === active.conversationId)
  const title = conversation ? conversationTitle(conversation, people, currentUserId) : 'Call'
  const participants = call?.participants ?? []
  const preview = pickPreview({
    selfId: active.participantId,
    participants,
    remote: active.remote,
    speaking: active.speaking,
    local: active.local,
  })
  const joining = active.state === 'joining'
  const previewName = preview ? (people.byId.get(participants.find((entry) => entry.id === preview.participantId)?.user_id ?? '')?.name ?? '') : ''

  if (collapsed) {
    return (
      <div className="flex flex-col items-center gap-1 rounded-lg border border-sidebar-border bg-sidebar-accent/60 p-1">
        <Tip label={`In call · ${title}`} side="right">
          <span className="flex size-8 items-center justify-center">
            <SignalBars level={active.level} />
          </span>
        </Tip>
        <MuteButton muted={active.local.muted} />
        <LeaveButton />
      </div>
    )
  }

  return (
    <section aria-label="Call" className="flex flex-col gap-2 rounded-lg border border-sidebar-border bg-sidebar-accent/60 p-2 text-xs">
      <div
        className={cn(
          'grid transition-[grid-template-rows,opacity] duration-200 ease-[cubic-bezier(0.23,1,0.32,1)] motion-reduce:transition-none',
          preview ? 'grid-rows-[1fr] opacity-100' : 'grid-rows-[0fr] opacity-0',
        )}
      >
        <div className="min-h-0 overflow-hidden">
          {preview ? (
            <div className="group relative aspect-video overflow-hidden rounded-md bg-black">
              <button type="button" className="absolute inset-0 cursor-pointer" aria-label="Expand the call" onClick={() => setExpanded(true)}>
                <MediaVideo stream={preview.stream} fit={preview.kind === 'screen' ? 'contain' : 'cover'} mirror={preview.kind === 'camera' && preview.participantId === active.participantId} />
              </button>
              <span className="pointer-events-none absolute bottom-1 left-1 inline-flex items-center gap-1 rounded bg-black/60 px-1.5 py-0.5 text-[10px] text-white">
                {preview.kind === 'screen' ? <Monitor className="size-3" /> : null}
                {preview.kind === 'screen' ? `${previewName}'s screen` : previewName}
              </span>
              <span className="absolute top-1 right-1 flex gap-1 opacity-0 transition-opacity duration-150 group-hover:opacity-100 focus-within:opacity-100">
                {canPopOut() ? (
                  <Tip label="Pop out">
                    <button type="button" className="flex size-6 items-center justify-center rounded bg-black/60 text-white" onClick={() => void popOut()}>
                      <Screenmirroring className="size-3.5" />
                    </button>
                  </Tip>
                ) : null}
                <Tip label="Expand">
                  <button type="button" className="flex size-6 items-center justify-center rounded bg-black/60 text-white" onClick={() => setExpanded(true)}>
                    <Maximize4 className="size-3.5" />
                  </button>
                </Tip>
              </span>
            </div>
          ) : null}
        </div>
      </div>

      <div className="flex min-w-0 items-center gap-1.5">
        <SignalBars level={active.level} sample={worst(active.stats)} />
        <span className={cn('font-semibold', active.level === 'good' ? 'text-emerald-500' : active.level === 'weak' ? 'text-amber-500' : 'text-red-500')}>
          {joining ? 'Joining…' : 'In call'}
        </span>
        <span className="min-w-0 truncate text-sidebar-nav-muted">
          · {title}
          {elapsed ? ` · ${elapsed}` : ''}
        </span>
        {!preview ? (
          <Tip label="Expand">
            <button type="button" className="ml-auto flex size-6 shrink-0 items-center justify-center rounded text-sidebar-nav hover:bg-black/5 dark:hover:bg-white/5" onClick={() => setExpanded(true)}>
              <Maximize4 className="size-3.5" />
            </button>
          </Tip>
        ) : null}
      </div>

      {participants.length > 0 && !preview ? (
        <div className="flex flex-wrap gap-1">
          {participants.map((participant) => {
            const user = people.byId.get(participant.user_id)
            const speaking = active.speaking.includes(participant.id)
            return (
              <Tip key={participant.id} label={`${user?.name ?? 'Unknown'}${participant.muted ? ' · muted' : ''}`}>
                <span className={cn('relative rounded-full transition-shadow duration-150', speaking && 'ring-2 ring-emerald-500 ring-offset-1 ring-offset-sidebar')}>
                  <UserAvatar user={user} size={22} />
                  {participant.muted ? (
                    <span className="absolute -right-1 -bottom-1 flex size-3 items-center justify-center rounded-full bg-sidebar text-red-500">
                      <MicrophoneSlash className="size-2.5" />
                    </span>
                  ) : null}
                </span>
              </Tip>
            )
          })}
        </div>
      ) : null}

      <div className="flex items-center gap-1">
        <MuteButton muted={active.local.muted} />
        <ControlButton label={active.local.deafened ? 'Undeafen' : 'Deafen'} on={active.local.deafened} warn onClick={callActions.toggleDeafen}>
          <Headphones />
        </ControlButton>
        <ControlButton label={active.local.camera ? 'Turn camera off' : 'Turn camera on'} on={active.local.camera} onClick={callActions.toggleCamera}>
          {active.local.camera ? <Video /> : <VideoSlash />}
        </ControlButton>
        <ControlButton label={active.local.screen ? 'Stop sharing' : 'Share screen'} on={active.local.screen} onClick={() => callActions.toggleScreen()}>
          <Monitor />
        </ControlButton>
        <span className="flex-1" />
        <LeaveButton />
      </div>
    </section>
  )
}

function MuteButton({ muted }: { muted: boolean }) {
  return (
    <ControlButton label={muted ? 'Unmute' : 'Mute'} on={muted} warn onClick={callActions.toggleMute}>
      {muted ? <MicrophoneSlash /> : <Microphone2 />}
    </ControlButton>
  )
}

function LeaveButton() {
  return (
    <Tip label="Leave call">
      <button
        type="button"
        aria-label="Leave call"
        className="flex size-7 items-center justify-center rounded-md bg-red-500 text-white transition-[background-color,scale] duration-120 hover:bg-red-600 active:scale-95 [&_svg]:size-4"
        onClick={() => void leaveCall()}
      >
        <PhoneHangup />
      </button>
    </Tip>
  )
}

/** A toggle of the call. `warn` colours it red while on (mute, deafen); otherwise it shows pink while on. */
export function ControlButton({ label, on, warn, onClick, children }: { label: string; on?: boolean; warn?: boolean; onClick: () => void; children: React.ReactNode }) {
  return (
    <Tip label={label}>
      <button
        type="button"
        aria-label={label}
        aria-pressed={on}
        onClick={onClick}
        className={cn(
          'flex size-7 items-center justify-center rounded-md transition-[background-color,color,scale] duration-120 active:scale-95 [&_svg]:size-4',
          on
            ? warn
              ? 'bg-red-500/15 text-red-500'
              : 'bg-primary/15 text-primary'
            : 'bg-black/5 text-sidebar-nav hover:bg-black/10 dark:bg-white/8 dark:hover:bg-white/12',
        )}
      >
        {children}
      </button>
    </Tip>
  )
}

/** mm:ss (or h:mm:ss) since the call started, updated every second. */
function useElapsed(startedAt: number | null): string | null {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    if (startedAt === null) return
    const timer = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(timer)
  }, [startedAt])
  if (startedAt === null) return null
  const seconds = Math.max(0, Math.floor((now - startedAt) / 1000))
  const hours = Math.floor(seconds / 3600)
  const minutes = Math.floor((seconds % 3600) / 60)
  const rest = String(seconds % 60).padStart(2, '0')
  return hours > 0 ? `${hours}:${String(minutes).padStart(2, '0')}:${rest}` : `${String(minutes).padStart(2, '0')}:${rest}`
}

function worst(stats: Record<string, import('@orbit/calls/quality').Sample>) {
  return Object.values(stats).sort((a, b) => b.rttMs + b.loss * 5000 - (a.rttMs + a.loss * 5000))[0]
}
