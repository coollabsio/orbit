import { useSyncExternalStore } from 'react'
import { Alert, AppRegistry, Platform, Vibration } from 'react-native'
import InCallManager from 'react-native-incall-manager'
import { errorText } from '@orbit/calls/errors'
import { watchCallSounds } from '@orbit/calls/sounds'
import { createCallStore, type CallStoreState } from '@orbit/calls/store'
import { callKit } from '../../modules/orbit-callkit'
import { nativePlatform } from './adapter'
import { createCallKit, type CallKitControl } from './callkit'
import { keepRunning } from './keepRunning'
import { callSoundsOn } from './soundPrefs'
import { nativeCallSounds } from './sounds'
import { beforeSignOut } from '../sign-out'

/** One id for this run of the app: the server treats it as one device, and a new run takes over its call. */
const deviceId = `app-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`

export const callStore = createCallStore({
  platform: nativePlatform,
  deviceId: () => deviceId,
  noise: () => 'standard',
  ringsHere: (ring) => ringsInApp(ring),
  // A call that ended by itself says why: the call bar is gone.
  onEnded: ({ reason, error, workspaceId, conversationId }) => {
    if (reason === 'replaced') Alert.alert('You joined the call on another device')
    if (reason !== 'dropped') return
    const rejoin = () => void callStore.joinCall(conversationId, { video: false }).catch((failure: unknown) => Alert.alert('The call could not start', errorText(failure, 'Try again.')))
    Alert.alert('You were disconnected from the call', error, callStore.get().workspaceId === workspaceId ? [{ text: 'Close', style: 'cancel' }, { text: 'Rejoin', onPress: rejoin }] : undefined)
  },
  onDeviceError: (device, error) => {
    console.warn(`[calls] ${device} failed`, error)
    Alert.alert('The camera could not start', errorText(error, 'Try again.'))
  },
})

const RING_VIBRATION = [0, 600, 400]

// Joining, leaving, the others coming and going, mute and deafen, and the rings.
watchCallSounds(
  callStore,
  nativeCallSounds({
    module: callKit,
    vibrate: (on) => (on ? Vibration.vibrate(RING_VIBRATION, true) : Vibration.cancel()),
    systemRing: (on) => (on ? InCallManager.startRingtone('_DEFAULT_', RING_VIBRATION, 'playback', 30) : InCallManager.stopRingtone()),
  }),
  callSoundsOn,
)

// A call does not outlive the session: its microphone goes off, and the others see the user leave.
beforeSignOut(() => callStore.leaveCall())

/** CallKit and VoIP pushes, on an iPhone build that has them. */
export const callKitControl: CallKitControl | null = callKit ? createCallKit(callKit, callStore) : null

// Android: a call goes on while the phone is locked or another app is open.
if (callKit && Platform.OS === 'android') {
  const task = 'OrbitCall'
  const untilCallEnds = keepRunning(callStore, () => callKit?.keepRunning(task))
  AppRegistry.registerHeadlessTask(task, () => untilCallEnds)
}

// Before sign-out the server forgets this phone's VoIP token.
if (callKitControl) beforeSignOut(() => callKitControl.signOut())

/** A ring shows in the app unless the system call screen rings for it on this iPhone. */
export function ringsInApp(ring: { system: boolean; call: { id: string } }): boolean {
  return callKitControl?.ringsInApp(ring) ?? true
}

// The phone's call audio route (earpiece, speaker, Bluetooth) and the proximity sensor follow the call. On an iPhone
// CallKit owns the audio session and the proximity sensor (the speaker switch still works); Android's telecom service
// leaves them to the app.
let audioOn = false
if (!callKitControl || Platform.OS === 'android') callStore.subscribe(() => {
  const active = callStore.get().active
  const inCall = active !== null && active.state !== 'ended'
  if (inCall && !audioOn) {
    InCallManager.start({ media: active.local.camera ? 'video' : 'audio' })
    audioOn = true
  } else if (!inCall && audioOn) {
    InCallManager.stop()
    audioOn = false
  }
})

export function useCallStore<T>(select: (state: CallStoreState) => T): T {
  return useSyncExternalStore(callStore.subscribe, () => select(callStore.get()))
}

export function setSpeaker(on: boolean) {
  InCallManager.setForceSpeakerphoneOn(on)
}
