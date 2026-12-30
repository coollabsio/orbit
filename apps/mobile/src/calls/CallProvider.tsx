import { useEffect, useMemo, useRef, type ReactNode } from 'react'
import * as Notifications from 'expo-notifications'
import { Platform, View } from 'react-native'
import { createCallApi } from '@orbit/calls/api'
import { layerWishes } from '@orbit/calls/wishes'

import { useOrbit } from '../orbit-context'
import { CallBar } from './CallBar'
import { RingOverlay } from './RingOverlay'
import { callKitControl, callStore, useCallStore } from './store'
import { registerFcmDevice, registerVoipDevice, removeFcmDevice, removeVoipDevice } from '../data/account-api'
import { registerRingDevice } from './ringDevice'
import { apnsEnvironment, deviceLabel, relayDevice } from '../push'

/** The calls of the open workspace: the call bar over every screen and the ring of an incoming call. */
export function CallLayer({ children }: { children: ReactNode }) {
  const { client, workspaceId, selectWorkspace } = useOrbit()
  const api = useMemo(() => createCallApi(client, workspaceId), [client, workspaceId])
  useEffect(() => {
    void callStore.attachWorkspace(workspaceId, api, () => api.list())
  }, [workspaceId, api])
  // The system call screen: answers and hang-ups there act in this signed-in app.
  const select = useRef(selectWorkspace)
  select.current = selectWorkspace
  useEffect(() => {
    callKitControl?.setContext({
      workspaceId,
      selectWorkspace: (id) => select.current(id),
      decline: (workspace, callId) => createCallApi(client, workspace).decline(callId),
      registerToken: (token) =>
        registerRingDevice(
          {
            os: Platform.OS,
            notificationsAllowed: async () => (await Notifications.getPermissionsAsync()).granted,
            registerVoip: async (voip) => registerVoipDevice(client, { ...(await relayDevice(voip, await apnsEnvironment())), label: deviceLabel() }),
            registerFcm: (fcm) => registerFcmDevice(client, { token: fcm, label: deviceLabel(), rings: true }),
          },
          token,
        ),
      removeDevice: (id) => (Platform.OS === 'android' ? removeFcmDevice(client, id) : removeVoipDevice(client, id)),
    })
  }, [client, workspaceId])
  useEffect(() => () => callKitControl?.setContext(null), [client])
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
