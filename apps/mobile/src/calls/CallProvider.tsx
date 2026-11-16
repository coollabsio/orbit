import { useEffect, useMemo, type ReactNode } from 'react'
import { View } from 'react-native'
import { createCallApi } from '@orbit/calls/api'

import { useOrbit } from '../orbit-context'
import { CallBar } from './CallBar'
import { RingOverlay } from './RingOverlay'
import { callStore } from './store'

/** The calls of the open workspace: the call bar over every screen and the ring of an incoming call. */
export function CallLayer({ children }: { children: ReactNode }) {
  const { client, workspaceId } = useOrbit()
  const api = useMemo(() => createCallApi(client, workspaceId), [client, workspaceId])
  useEffect(() => {
    void callStore.attachWorkspace(workspaceId, api, () => api.list())
  }, [workspaceId, api])
  return (
    <View className="flex-1">
      {children}
      <CallBar />
      <RingOverlay decline={api.decline} />
    </View>
  )
}
