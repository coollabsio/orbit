import { useState } from 'react'
import { Call, Video } from 'reicon-react'
import { toast } from 'sonner'
import { Tip } from '@/components/common/Tip'
import { Button } from '@/components/ui/button'
import type { Conversation } from '@/features/chat/api/types'
import { errorText } from '@orbit/calls/errors'
import { useCallsEnabled } from '../enabled'
import { joinCall, useCallStore } from '../store'
import { LiveWave } from './LiveWave'

/**
 * The call buttons of a conversation header. A DM rings: Call and Video. A channel is drop-in: "Join call (n)"
 * while a call is open, else "Start call". For a public channel the user is not in, joining also joins the channel.
 */
export function CallButtons({ conversation }: { conversation: Conversation }) {
  const call = useCallStore((store) => store.calls.calls[conversation.id])
  const here = useCallStore((store) => store.active?.conversationId === conversation.id && store.active.state !== 'ended')
  const [busy, setBusy] = useState(false)
  const enabled = useCallsEnabled()
  if (conversation.archived || !enabled) return null
  const start = (video: boolean) => {
    setBusy(true)
    joinCall(conversation.id, { video })
      .catch((error: unknown) => toast.error(errorText(error, 'The call could not start.')))
      .finally(() => setBusy(false))
  }
  if (here) return null
  if (call && call.participants.length > 0) {
    return (
      <Button type="button" size="sm" disabled={busy} className="bg-emerald-500 text-emerald-950 hover:bg-emerald-400" onClick={() => start(false)}>
        <LiveWave className="text-emerald-950" />
        Join call ({call.participants.length})
      </Button>
    )
  }
  if (conversation.kind === 'dm') {
    return (
      <>
        <Tip label="Start a voice call" side="bottom">
          <Button type="button" variant="ghost" size="icon" disabled={busy} className="text-muted-foreground" aria-label="Start a voice call" onClick={() => start(false)}>
            <Call size={20} />
          </Button>
        </Tip>
        <Tip label="Start a video call" side="bottom">
          <Button type="button" variant="ghost" size="icon" disabled={busy} className="text-muted-foreground" aria-label="Start a video call" onClick={() => start(true)}>
            <Video size={20} />
          </Button>
        </Tip>
      </>
    )
  }
  return (
    <Tip label="Start a call in this channel" side="bottom">
      <Button type="button" variant="ghost" size="icon" disabled={busy} className="text-muted-foreground" aria-label="Start a call" onClick={() => start(false)}>
        <Call size={20} />
      </Button>
    </Tip>
  )
}
