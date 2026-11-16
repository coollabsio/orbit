import { useSyncExternalStore } from 'react'
import { CallSession, type SessionSnapshot } from '@orbit/calls/session'
import { emptyCalls, reduceCalls, seedCalls, type CallsState } from '@orbit/calls/state'
import type { CallApi, CallView, CallWire } from '@orbit/calls/types'
import { browserPlatform } from './adapter'
import { readCallPrefs } from './prefs'
import { startRing, stopRing } from './ringtone'

/**
 * The calls of the open workspace (for the sidebar marks and the chat rows), the calls that ring for this user, and
 * this tab's own call. One store for the page: a tab is in at most one call.
 */
type Store = {
  workspaceId: string | null
  api: CallApi | null
  calls: CallsState
  session: CallSession | null
  /** The session's state, kept here so one subscription sees everything. */
  active: SessionSnapshot | null
  /** The call view is open in the main area (not only the sidebar panel). */
  expanded: boolean
}

let store: Store = { workspaceId: null, api: null, calls: emptyCalls, session: null, active: null, expanded: false }
const listeners = new Set<() => void>()
let stopSession: (() => void) | null = null

function set(change: Partial<Store>) {
  store = { ...store, ...change }
  const ringing = Object.keys(store.calls.ringing).length > 0 && !store.session
  if (ringing) startRing()
  else stopRing()
  for (const listener of listeners) listener()
}

function subscribe(listener: () => void) {
  listeners.add(listener)
  return () => listeners.delete(listener)
}

export function useCallStore<T>(select: (store: Store) => T): T {
  return useSyncExternalStore(subscribe, () => select(store))
}

/** A tab id, kept for the life of the tab: the server treats each tab as one device. */
function deviceId(): string {
  const key = 'orbit:call-device'
  let id = window.sessionStorage.getItem(key)
  if (!id) {
    id = crypto.randomUUID()
    window.sessionStorage.setItem(key, id)
  }
  return id
}

/** The workspace changed (or the store starts): its open calls replace the old ones. */
export async function attachWorkspace(workspaceId: string, api: CallApi, list: () => Promise<CallView[]>) {
  if (store.workspaceId !== workspaceId) set({ workspaceId, api, calls: emptyCalls })
  else set({ api })
  try {
    const calls = await list()
    if (store.workspaceId === workspaceId) set({ calls: { ...seedCalls(calls), ringing: store.calls.ringing } })
  } catch (error) {
    console.warn('[calls] open calls not read', error)
  }
}

/** A frame of the live socket: a chat call event or a `call` signal. */
export function handleCallWire(workspaceId: string, wire: CallWire) {
  // Rings reach every tab of the user; a tab shows the ones of its own workspace.
  if (wire.type === 'call.ring' && wire.workspace_id !== workspaceId) return
  if (workspaceId !== store.workspaceId) return
  const calls = reduceCalls(store.calls, wire)
  if (calls !== store.calls) set({ calls })
  store.session?.onWire(wire)
}

/** Passed to `ChatProvider`: the live socket's call frames reach the store. */
export function onCallEvent(workspaceId: string, event: { type: string }) {
  handleCallWire(workspaceId, event as CallWire)
}

/** The live socket connected again: the session reads the signals it missed. */
export function handleReconnect() {
  void store.session?.onReconnect()
}

/** Starts or joins the call of a conversation. A call this tab is in already is left first. */
export async function joinCall(conversationId: string, { video }: { video: boolean }) {
  const api = store.api
  if (!api) return
  if (store.session && store.active?.conversationId === conversationId && store.active.state !== 'ended') return
  await leaveCall()
  const session = new CallSession(browserPlatform, api, { deviceId: deviceId(), noise: readCallPrefs().noise })
  stopSession = session.subscribe(() => {
    const active = session.snapshot()
    if (active.state === 'ended') {
      stopSession?.()
      stopSession = null
      set({ session: null, active: null, expanded: false })
    } else {
      set({ active })
    }
  })
  set({ session, active: session.snapshot() })
  try {
    await session.join(conversationId, { video })
  } catch (error) {
    stopSession?.()
    stopSession = null
    set({ session: null, active: null })
    throw error
  }
}

export async function leaveCall() {
  const session = store.session
  if (session) await session.leave()
}

export async function acceptRing(callId: string, { video }: { video: boolean }) {
  const ring = store.calls.ringing[callId]
  if (!ring) return
  await joinCall(ring.call.conversation_id, { video })
}

export async function declineRing(callId: string, decline: (callId: string) => Promise<void>) {
  const { [callId]: _declined, ...ringing } = store.calls.ringing
  set({ calls: { ...store.calls, ringing } })
  await decline(callId).catch((error) => console.warn('[calls] decline failed', error))
}

/** This tab's call now, outside React (page hide). */
export function currentCall(): SessionSnapshot | null {
  return store.active
}

export function setExpanded(expanded: boolean) {
  set({ expanded })
}

export const callActions = {
  toggleMute: () => store.session && store.active && void store.session.setMuted(!store.active.local.muted),
  toggleDeafen: () => store.session && store.active && void store.session.setDeafened(!store.active.local.deafened),
  toggleCamera: () => store.session && store.active && void store.session.setCamera(!store.active.local.camera),
  toggleScreen: (smooth = false) => {
    if (!store.session || !store.active) return
    if (store.active.local.screen) void store.session.stopScreen()
    else void store.session.startScreen({ smooth }).catch((error) => console.warn('[calls] screen share failed', error))
  },
}
