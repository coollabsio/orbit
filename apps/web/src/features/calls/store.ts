import { useSyncExternalStore } from 'react'
import { toast } from 'sonner'
import { errorText } from '@orbit/calls/errors'
import { watchCallSounds } from '@orbit/calls/sounds'
import { createCallStore, type CallStoreState, type EndedCall } from '@orbit/calls/store'
import type { CallWire } from '@orbit/calls/types'
import { browserPlatform } from './adapter'
import { beforeSignOut } from '@/lib/signOut'
import { getSoundSettings } from '@/lib/sounds'
import { readCallPrefs } from './prefs'
import { browserCallSounds } from './sounds'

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
  onEnded,
  onDeviceError,
})

// Joining, leaving, the others coming and going, mute and deafen, and the rings.
watchCallSounds(callStore, browserCallSounds, () => getSoundSettings().calls)

// A call does not outlive the session: its microphone goes off, and the others see the user leave.
beforeSignOut(() => callStore.leaveCall())

/** A call that ended by itself says why: the panel is gone. */
function onEnded({ reason, error, workspaceId, conversationId }: EndedCall) {
  if (reason === 'replaced') toast('You joined the call on another device.')
  else if (reason === 'ended') toast('The call ended.')
  else {
    const rejoin = () => {
      if (callStore.get().workspaceId !== workspaceId) return
      callStore.joinCall(conversationId, { video: false }).catch((failure: unknown) => toast.error(errorText(failure, 'The call could not start.')))
    }
    toast.error(error ?? 'You were disconnected from the call.', { duration: 15_000, action: callStore.get().workspaceId === workspaceId ? { label: 'Rejoin', onClick: rejoin } : undefined })
  }
}

function onDeviceError(device: 'camera' | 'screen', error: unknown) {
  console.warn(`[calls] ${device} failed`, error)
  // The screen picker was closed: nothing is wrong.
  if (device === 'screen' && (error as { name?: string } | null)?.name === 'NotAllowedError') return
  toast.error(errorText(error, device === 'camera' ? 'The camera could not start.' : 'The screen could not be shared.'))
}

/** Joins from a place with no form of its own: a failure shows as a toast. */
export function joinOrToast(join: Promise<void>) {
  join.catch((error: unknown) => toast.error(errorText(error, 'The call could not start.')))
}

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
