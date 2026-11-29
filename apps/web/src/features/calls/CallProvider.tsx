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

/** The call is left when the shell does not come back within a moment. */
let leaving: ReturnType<typeof setTimeout> | undefined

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
  // The network is back, or the page woke (a laptop that slept): the call looks at once whether it goes on.
  useEffect(() => {
    const wake = () => document.visibilityState === 'visible' && handleReconnect()
    window.addEventListener('online', wake)
    window.addEventListener('pageshow', wake)
    document.addEventListener('visibilitychange', wake)
    return () => {
      window.removeEventListener('online', wake)
      window.removeEventListener('pageshow', wake)
      document.removeEventListener('visibilitychange', wake)
    }
  }, [])
  // The app's shell went away (the session ended, a page without the shell): no call goes on where nobody sees it. Not
  // at once, as a remount (StrictMode, a hot update) is no reason to leave.
  useEffect(() => {
    clearTimeout(leaving)
    return () => {
      leaving = setTimeout(() => void callStore.leaveCall(), 500)
    }
  }, [])
  // Leaving the page leaves the call, so the others do not wait 30 seconds for this device.
  useEffect(() => {
    const leave = () => {
      const active = currentCall()
      if (active?.callId && active.participantId) {
        // `keepalive`: the request outlives the page. In the workspace of the call, not the one that shows.
        void fetch(`/api/v1/workspaces/${callStore.get().sessionWorkspaceId ?? workspaceId}/chat/calls/${active.callId}/leave`, {
          method: 'POST',
          keepalive: true,
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ participant_id: active.participantId }),
        }).catch(() => {})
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
