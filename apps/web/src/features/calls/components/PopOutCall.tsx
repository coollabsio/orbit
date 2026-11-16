import { MicrophoneSlash, Microphone2, PhoneHangup } from 'reicon-react'
import { cn } from 'cn'
import { pickPreview } from '../preview'
import { callActions, leaveCall, useCallStore } from '../store'
import { MediaVideo } from './MediaVideo'
import { pictureInPicture } from './popOut'

/** The popped-out call: the preview, mute and leave. It closes when the call ends. */
export function PopOutCall() {
  const active = useCallStore((store) => store.active)
  if (!active) {
    pictureInPicture()?.window?.close()
    return null
  }
  const preview = pickPreview({
    selfId: active.participantId,
    participants: active.call?.participants ?? [],
    remote: active.remote,
    speaking: active.speaking,
    local: active.local,
  })
  return (
    <div className="relative h-screen w-screen bg-black text-white">
      {preview ? <MediaVideo stream={preview.stream} fit={preview.kind === 'screen' ? 'contain' : 'cover'} /> : <div className="flex h-full items-center justify-center text-sm opacity-70">Voice call</div>}
      <div className="absolute inset-x-0 bottom-2 flex justify-center gap-2">
        <button
          type="button"
          aria-label={active.local.muted ? 'Unmute' : 'Mute'}
          onClick={callActions.toggleMute}
          className={cn('flex size-9 items-center justify-center rounded-full [&_svg]:size-4', active.local.muted ? 'bg-red-500/80' : 'bg-white/20')}
        >
          {active.local.muted ? <MicrophoneSlash /> : <Microphone2 />}
        </button>
        <button type="button" aria-label="Leave call" onClick={() => void leaveCall()} className="flex size-9 items-center justify-center rounded-full bg-red-500 [&_svg]:size-4">
          <PhoneHangup />
        </button>
      </div>
    </div>
  )
}
