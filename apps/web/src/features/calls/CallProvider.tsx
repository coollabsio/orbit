import { useEffect, useMemo, useRef } from 'react'
import { apiClient } from '@/api/client'
import { useConnectionStatus } from '@/features/chat/api/liveStore'
import { createCallApi } from '@orbit/calls/api'
import { useCallPrefs } from './prefs'
import { attachWorkspace, callActions, currentCall, handleReconnect, useCallStore } from './store'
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
      void attachWorkspace(workspaceId, api, () => api.list())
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
