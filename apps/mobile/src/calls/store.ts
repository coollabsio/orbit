import { useSyncExternalStore } from 'react'
import InCallManager from 'react-native-incall-manager'
import { createCallStore, type CallStoreState } from '@orbit/calls/store'
import { nativePlatform } from './adapter'

/** One id for this run of the app: the server treats it as one device, and a new run takes over its call. */
const deviceId = `app-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`

export const callStore = createCallStore({
  platform: nativePlatform,
  deviceId: () => deviceId,
  noise: () => 'standard',
  onRinging: (ringing) => {
    if (ringing) InCallManager.startRingtone('_DEFAULT_', [0, 600, 400], 'playback', 30)
    else InCallManager.stopRingtone()
  },
})

// The phone's call audio route (earpiece, speaker, Bluetooth) and the proximity sensor follow the call.
let audioOn = false
callStore.subscribe(() => {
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
