import { useEffect, useMemo, useRef } from 'react'
import { useLocation, useNavigate } from 'react-router'
import { toast } from 'sonner'
import { errorText } from '@orbit/calls/errors'
import { apiClient } from '@/api/client'
import { useConnectionStatus } from '@/features/chat/api/liveStore'
import { createCallApi } from '@orbit/calls/api'
import { useCallPrefs } from './prefs'
import { layerWishes } from '@orbit/calls/wishes'
import { attachWorkspace, callActions, callStore, currentCall, handleReconnect, useCallStore } from './store'
import { pickPreview } from './preview'
import { callToAnswer, withoutCallLink } from './callLink'
import { CallAudio } from './components/MediaVideo'
import { CallView } from './components/CallView'
import { RingCard } from './components/RingCard'
import { useCommand } from '@/shortcuts/useCommand'

/**
 * Keeps the calls of the open workspace current, plays the remote audio of this tab's call, and shows the ring
 * card and the expanded call. Mount once, inside `ChatProvider`.
 */
export function CallProvider({ workspaceId }: { workspaceId: string }) {
  const api = useMemo(() => createCallApi(apiClient, workspaceId), [workspaceId])
  const status = useConnectionStatus()
  const wasConnected = useRef(false)
  useEffect(() => {
    void attachWorkspace(workspaceId, api, () => api.list())
  }, [workspaceId, api])
  // The socket came back: the open calls are read again, and the call reads the signals it missed.
  useEffect(() => {
    const connected = status === 'connected'
    if (connected && wasConnected.current === false) {
      void callStore.refresh()
      handleReconnect()
    }
    wasConnected.current = connected
  }, [status, workspaceId, api])
  // Leaving the page leaves the call, so the others do not wait 30 seconds for this device.
  useEffect(() => {
    const leave = () => {
      const active = currentCall()
      if (active?.callId && active.participantId) {
        navigator.sendBeacon?.(
          `/api/v1/workspaces/${workspaceId}/chat/calls/${active.callId}/leave`,
          new Blob([JSON.stringify({ participant_id: active.participantId })], { type: 'application/json' }),
        )
      }
    }
    window.addEventListener('pagehide', leave)
    return () => window.removeEventListener('pagehide', leave)
  }, [workspaceId])
  // Through the SFU: the camera layer to receive of each person, from how big their tile is now.
  const session = useCallStore((store) => store.session)
  const expanded = useCallStore((store) => store.expanded)
  const activeCall = useCallStore((store) => store.active)
  const wishes = activeCall?.call?.route === 'sfu' ? JSON.stringify(wishesFor(activeCall, expanded)) : null
  useEffect(() => {
    if (session && wishes) session.setWants(JSON.parse(wishes))
  }, [session, wishes])
  // A ring notification was answered: join that call once the workspace's calls are read, then drop the link.
  const location = useLocation()
  const navigate = useNavigate()
  const attached = useCallStore((store) => store.workspaceId === workspaceId)
  useEffect(() => {
    const answer = callToAnswer(location.pathname, location.search)
    if (!answer || !attached) return
    navigate({ pathname: location.pathname, search: withoutCallLink(location.search) }, { replace: true })
    void callStore.answerCall(answer.callId, answer.conversationId, { video: false }).catch((error: unknown) => toast.error(errorText(error, 'The call could not start.')))
  }, [location.pathname, location.search, attached, navigate])
  useCommand('call.mute', callActions.toggleMute)
  useCommand('call.deafen', callActions.toggleDeafen)
  const active = useCallStore((store) => store.active)
  const { speaker } = useCallPrefs()
  const streams = active ? Object.values(active.remote).flatMap((media) => [media.main, media.screen].filter((stream): stream is MediaStream => Boolean(stream))) : []
  return (
    <>
      {streams.length > 0 ? <CallAudio streams={streams} speaker={speaker} /> : null}
      <RingCard decline={api.decline} />
      <CallView />
    </>
  )
}

function wishesFor(active: NonNullable<ReturnType<typeof callStore.get>['active']>, expanded: boolean) {
  const participants = active.call?.participants ?? []
  const preview = pickPreview({
    selfId: active.participantId,
    participants,
    remote: active.remote,
    speaking: active.speaking,
    local: active.local,
  })
  return layerWishes({
    participants: participants.map((participant) => participant.id),
    selfId: active.participantId,
    view: expanded ? 'full' : 'panel',
    previewId: preview?.participantId ?? participants.find((participant) => participant.camera && participant.id !== active.participantId)?.id ?? null,
    sharing: participants.some((participant) => participant.screen),
  })
}
