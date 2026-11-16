import { useEffect, useMemo, type ReactNode } from 'react'
import { View } from 'react-native'
import { createCallApi } from '@orbit/calls/api'
import { layerWishes } from '@orbit/calls/wishes'

import { useOrbit } from '../orbit-context'
import { CallBar } from './CallBar'
import { RingOverlay } from './RingOverlay'
import { callStore, useCallStore } from './store'

/** The calls of the open workspace: the call bar over every screen and the ring of an incoming call. */
export function CallLayer({ children }: { children: ReactNode }) {
  const { client, workspaceId } = useOrbit()
  const api = useMemo(() => createCallApi(client, workspaceId), [client, workspaceId])
  useEffect(() => {
    void callStore.attachWorkspace(workspaceId, api, () => api.list())
  }, [workspaceId, api])
  // Through the SFU: video only while the call screen shows it (the call bar has none).
  const session = useCallStore((state) => state.session)
  const open = useCallStore((state) => state.expanded)
  const participants = useCallStore((state) => state.active?.call?.participants)
  const self = useCallStore((state) => state.active?.participantId ?? null)
  const sfu = useCallStore((state) => state.active?.call?.route === 'sfu')
  const wishes = sfu && participants
    ? JSON.stringify(layerWishes({ participants: participants.map((participant) => participant.id), selfId: self, view: open ? 'full' : 'none', previewId: null, sharing: participants.some((participant) => participant.screen) }))
    : null
  useEffect(() => {
    if (session && wishes) session.setWants(JSON.parse(wishes))
  }, [session, wishes])
  return (
    <View className="flex-1">
      {children}
      <CallBar />
      <RingOverlay decline={api.decline} />
    </View>
  )
}
