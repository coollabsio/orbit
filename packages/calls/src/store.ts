/**
 * The calls one client knows: the open calls of its workspace (sidebar marks, chat rows), the calls that ring for the
 * user, and this client's own call. A client (a browser tab, the app) is in at most one call. Each app wraps it in a
 * React hook with `useSyncExternalStore(store.subscribe, () => select(store.get()))`.
 */

import { CallSession, type CallPlatform, type EndReason, type SessionSnapshot } from './session'
import { emptyCalls, reduceCalls, seedCalls, type CallsState } from './state'
import type { CallApi, CallView, CallWire, NoiseMode } from './types'

export type CallStoreState = {
  workspaceId: string | null
  api: CallApi | null
  calls: CallsState
  session: CallSession | null
  /** The workspace of the session's call: it goes on while the app shows another one. */
  sessionWorkspaceId: string | null
  /** The session's state, kept here so one subscription sees everything. */
  active: SessionSnapshot | null
  /** The full call view is open. */
  expanded: boolean
  /** A call rings here: it rings for the user, this client is in no call, and `ringsHere` lets it ring. */
  ringing: boolean
}

export type EndedCall = { reason: EndReason; error?: string; workspaceId: string; conversationId: string; callId: string | null }

export type CallStoreOptions = {
  platform: CallPlatform
  /** One id for each tab or app install: the server treats it as one device. */
  deviceId: () => string
  noise: () => NoiseMode
  /** Whether this client rings for a ring (an iPhone whose system call screen rings for it does not). Default: all. */
  ringsHere?: (ring: CallsState['ringing'][string]) => boolean
  /** This client's call ended without the user's leave (the call ended, another device took over, the connection was lost). */
  onEnded?: (ended: EndedCall) => void
  /** The camera or the screen share did not start. */
  onDeviceError?: (device: 'camera' | 'screen', error: unknown) => void
  /** Heartbeats and stats; off in tests. */
  timers?: boolean
  /** A ring ends by itself after this, if its stop never comes (the server rings for 30 s). Default 35 s. */
  ringMs?: number
}

export type CallStore = ReturnType<typeof createCallStore>

export function createCallStore(options: CallStoreOptions) {
  let state: CallStoreState = { workspaceId: null, api: null, calls: emptyCalls, session: null, sessionWorkspaceId: null, active: null, expanded: false, ringing: false }
  const listeners = new Set<() => void>()
  let stopSession: (() => void) | null = null
  let lastList: (() => Promise<CallView[]>) | null = null
  /** One join at a time: two quick ones would each open a microphone. */
  let joins: Promise<void> = Promise.resolve()
  /** The frames that came while the open calls were read, for each read. */
  const reads = new Set<CallWire[]>()

  function set(change: Partial<CallStoreState>) {
    state = { ...state, ...change }
    state.ringing = Object.values(state.calls.ringing).some((entry) => options.ringsHere?.(entry) ?? true) && !state.session
    for (const listener of listeners) listener()
  }

  function clearSession() {
    stopSession?.()
    stopSession = null
    set({ session: null, sessionWorkspaceId: null, active: null, expanded: false })
  }

  async function leaveCall() {
    if (state.session) await state.session.leave()
  }

  /** `answer`: the call whose ring the user answers (see `CallSession.join`). */
  function joinCall(conversationId: string, options: { video: boolean; answer?: string }): Promise<void> {
    const join = joins.then(() => joinNow(conversationId, options))
    joins = join.catch(() => {})
    return join
  }

  async function joinNow(conversationId: string, { video, answer }: { video: boolean; answer?: string }) {
    const { api, workspaceId } = state
    if (!api || !workspaceId) return
    if (state.session && state.active?.conversationId === conversationId && state.active.state !== 'ended') return
    await leaveCall()
    const session = new CallSession(options.platform, api, { deviceId: options.deviceId(), noise: options.noise(), timers: options.timers })
    stopSession = session.subscribe(() => {
      if (state.session !== session) return
      const active = session.snapshot()
      if (active.state !== 'ended') return set({ active })
      clearSession()
      const reason = active.endedReason ?? 'ended'
      if (reason !== 'left' && reason !== 'error') {
        options.onEnded?.({ reason, error: active.error, workspaceId, conversationId, callId: active.callId })
      }
    })
    session.setPolling(workspaceId !== state.workspaceId)
    set({ session, sessionWorkspaceId: workspaceId, active: session.snapshot() })
    try {
      await session.join(conversationId, { video, answer })
    } catch (error) {
      if (state.session === session) clearSession()
      throw error
    }
  }

  async function readCalls(workspaceId: string, list: () => Promise<CallView[]>) {
    const frames: CallWire[] = []
    reads.add(frames)
    try {
      const open = await list()
      if (state.workspaceId !== workspaceId) return
      // What came meanwhile may be newer than the list: a call that ended must not come back.
      const { calls } = frames.reduce(reduceCalls, seedCalls(open))
      set({ calls: { calls, ringing: state.calls.ringing } })
      if (state.sessionWorkspaceId === workspaceId) state.session?.reconcile(open)
    } catch (error) {
      console.warn('[calls] open calls not read', error)
    } finally {
      reads.delete(frames)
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
      state.session?.setPolling(state.sessionWorkspaceId !== workspaceId)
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
      for (const frames of reads) frames.push(wire)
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
      // The call id goes with the join: if the caller hung up meanwhile, the server refuses it, never ringing them back.
      await joinCall(ring.call.conversation_id, { video, answer: callId })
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
      await joinCall(conversationId, { video, answer: callId })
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
      if (state.session && state.active) void state.session.setCamera(!state.active.local.camera).catch((error) => options.onDeviceError?.('camera', error))
    },
    toggleScreen(smooth = false) {
      if (!state.session || !state.active) return
      if (state.active.local.screen) void state.session.stopScreen()
      else void state.session.startScreen({ smooth }).catch((error) => options.onDeviceError?.('screen', error))
    },
  }
}
