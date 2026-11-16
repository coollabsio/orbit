import { useSyncExternalStore } from 'react'
import { createCallStore, type CallStoreState } from '@orbit/calls/store'
import type { CallWire } from '@orbit/calls/types'
import { browserPlatform } from './adapter'
import { readCallPrefs } from './prefs'
import { startRing, stopRing } from './ringtone'

/**
 * This page's device id. It lives in memory, not in `sessionStorage`: a duplicated tab copies `sessionStorage`, and two
 * tabs with one id would be one participant. A reload is a new device, and the server makes a new participant for it.
 */
const pageDevice = crypto.randomUUID()
const deviceId = () => pageDevice

/** This page's calls: one store for the page, as a tab is in at most one call. */
export const callStore = createCallStore({
  platform: browserPlatform,
  deviceId,
  noise: () => readCallPrefs().noise,
  onRinging: (ringing) => (ringing ? startRing() : stopRing()),
})

export function useCallStore<T>(select: (state: CallStoreState) => T): T {
  return useSyncExternalStore(callStore.subscribe, () => select(callStore.get()))
}

/** Passed to `ChatProvider`: the live socket's call frames reach the store. */
export function onCallEvent(workspaceId: string, event: { type: string }) {
  callStore.handleWire(workspaceId, event as CallWire)
}

/** This tab's call now, outside React (page hide). */
export const currentCall = () => callStore.get().active

export const { attachWorkspace, handleReconnect, joinCall, leaveCall, acceptRing, declineRing, setExpanded } = callStore
export const callActions = {
  toggleMute: callStore.toggleMute,
  toggleDeafen: callStore.toggleDeafen,
  toggleCamera: callStore.toggleCamera,
  toggleScreen: callStore.toggleScreen,
}
