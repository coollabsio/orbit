/**
 * The calls one client knows: the open calls of its workspace (sidebar marks, chat rows), the calls that ring for the
 * user, and this client's own call. A client (a browser tab, the app) is in at most one call. Each app wraps it in a
 * React hook with `useSyncExternalStore(store.subscribe, () => select(store.get()))`.
 */

import { CallSession, type CallPlatform, type SessionSnapshot } from './session'
import { emptyCalls, reduceCalls, seedCalls, type CallsState } from './state'
import type { CallApi, CallView, CallWire, NoiseMode } from './types'

export type CallStoreState = {
  workspaceId: string | null
  api: CallApi | null
  calls: CallsState
  session: CallSession | null
  /** The session's state, kept here so one subscription sees everything. */
  active: SessionSnapshot | null
  /** The full call view is open. */
  expanded: boolean
}

export type CallStoreOptions = {
  platform: CallPlatform
  /** One id for each tab or app install: the server treats it as one device. */
  deviceId: () => string
  noise: () => NoiseMode
  /** A call rings (and this client is in no call): play or stop the ring. */
  onRinging?: (ringing: boolean) => void
  /** Whether this client rings for a ring (an iPhone whose system call screen rings for it does not). Default: all. */
  ringsHere?: (ring: CallsState['ringing'][string]) => boolean
  /** Heartbeats and stats; off in tests. */
  timers?: boolean
  /** A ring ends by itself after this, if its stop never comes (the server rings for 30 s). Default 35 s. */
  ringMs?: number
}

export type CallStore = ReturnType<typeof createCallStore>

export function createCallStore(options: CallStoreOptions) {
  let state: CallStoreState = { workspaceId: null, api: null, calls: emptyCalls, session: null, active: null, expanded: false }
  const listeners = new Set<() => void>()
  let stopSession: (() => void) | null = null
  let ringing = false
  let lastList: (() => Promise<CallView[]>) | null = null

  function set(change: Partial<CallStoreState>) {
    state = { ...state, ...change }
    const ring = Object.values(state.calls.ringing).some((entry) => options.ringsHere?.(entry) ?? true) && !state.session
    if (ring !== ringing) {
      ringing = ring
      options.onRinging?.(ring)
    }
    for (const listener of listeners) listener()
  }

  function clearSession() {
    stopSession?.()
    stopSession = null
    set({ session: null, active: null, expanded: false })
  }

  async function leaveCall() {
    if (state.session) await state.session.leave()
  }

  async function joinCall(conversationId: string, { video }: { video: boolean }) {
    const api = state.api
    if (!api) return
    if (state.session && state.active?.conversationId === conversationId && state.active.state !== 'ended') return
    await leaveCall()
    const session = new CallSession(options.platform, api, { deviceId: options.deviceId(), noise: options.noise(), timers: options.timers })
    stopSession = session.subscribe(() => {
      const active = session.snapshot()
      if (active.state === 'ended') clearSession()
      else set({ active })
    })
    set({ session, active: session.snapshot() })
    try {
      await session.join(conversationId, { video })
    } catch (error) {
      clearSession()
      throw error
    }
  }

  async function readCalls(workspaceId: string, list: () => Promise<CallView[]>) {
    try {
      const calls = await list()
      if (state.workspaceId === workspaceId) set({ calls: { ...seedCalls(calls), ringing: state.calls.ringing } })
    } catch (error) {
      console.warn('[calls] open calls not read', error)
    }
  }

  return {
    get: () => state,
    subscribe(listener: () => void) {
      listeners.add(listener)
      return () => {
        listeners.delete(listener)
      }
    },

    /** The workspace changed (or the client starts): its open calls replace the old ones. */
    async attachWorkspace(workspaceId: string, api: CallApi, list: () => Promise<CallView[]>) {
      if (state.workspaceId !== workspaceId) set({ workspaceId, api, calls: emptyCalls })
      else set({ api })
      lastList = list
      await readCalls(workspaceId, list)
    },

    /** Reads the open calls again (the live socket reconnected or missed events). */
    async refresh() {
      if (state.workspaceId && lastList) await readCalls(state.workspaceId, lastList)
    },

    /** A frame of the live socket of `workspaceId`: a chat call event or a `call` signal. */
    handleWire(workspaceId: string, wire: CallWire) {
      // Rings reach every socket of the user; a client shows the ones of its own workspace.
      if (wire.type === 'call.ring' && wire.workspace_id !== workspaceId) return
      if (workspaceId !== state.workspaceId) return
      const calls = reduceCalls(state.calls, wire)
      if (calls !== state.calls) set({ calls })
      if (wire.type === 'call.ring') {
        const callId = wire.call.id
        setTimeout(() => {
          if (!state.calls.ringing[callId]) return
          const { [callId]: _expired, ...rest } = state.calls.ringing
          set({ calls: { ...state.calls, ringing: rest } })
        }, options.ringMs ?? 35_000)
      }
      state.session?.onWire(wire)
    },

    /** The live socket connected again: the session reads the signals it missed. */
    handleReconnect() {
      void state.session?.onReconnect()
    },

    joinCall,
    leaveCall,

    async acceptRing(callId: string, { video }: { video: boolean }) {
      const ring = state.calls.ringing[callId]
      if (!ring) return
      const { [callId]: _answered, ...rest } = state.calls.ringing
      set({ calls: { ...state.calls, ringing: rest } })
      await joinCall(ring.call.conversation_id, { video })
    },

    /**
     * Answers a ring that came from outside the app (a notification, the system call screen): the ring may not be
     * here. Joins only while that call is open, so an old notification never starts a new call.
     */
    async answerCall(callId: string, conversationId: string, { video }: { video: boolean }) {
      if (state.calls.ringing[callId]) {
        const { [callId]: _answered, ...rest } = state.calls.ringing
        set({ calls: { ...state.calls, ringing: rest } })
      }
      const open = () => state.calls.calls[conversationId]?.id === callId
      if (!open() && state.workspaceId && lastList) await readCalls(state.workspaceId, lastList)
      if (!open()) throw new Error('The call ended.')
      await joinCall(conversationId, { video })
    },

    async declineRing(callId: string, decline: (callId: string) => Promise<void>) {
      const { [callId]: _declined, ...rest } = state.calls.ringing
      set({ calls: { ...state.calls, ringing: rest } })
      await decline(callId).catch((error) => console.warn('[calls] decline failed', error))
    },

    /** Whether a ring rings here may have changed (an iPhone's system call screen rang, or did not): look again. */
    recheckRings() {
      set({ calls: { ...state.calls, ringing: { ...state.calls.ringing } } })
    },

    setExpanded(expanded: boolean) {
      set({ expanded })
    },

    toggleMute() {
      if (state.session && state.active) void state.session.setMuted(!state.active.local.muted)
    },
    toggleDeafen() {
      if (state.session && state.active) void state.session.setDeafened(!state.active.local.deafened)
    },
    toggleCamera() {
      if (state.session && state.active) void state.session.setCamera(!state.active.local.camera).catch((error) => console.warn('[calls] camera failed', error))
    },
    toggleScreen(smooth = false) {
      if (!state.session || !state.active) return
      if (state.active.local.screen) void state.session.stopScreen()
      else void state.session.startScreen({ smooth }).catch((error) => console.warn('[calls] screen share failed', error))
    },
  }
}
