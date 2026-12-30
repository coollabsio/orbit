import type { CallStore } from '@orbit/calls/store'
import type { CallKitEvent, CallKitNative, RingPayload } from '../../modules/orbit-callkit'

/** How long an answer on the call screen waits for the app to show its workspace before the call ends there. */
const ANSWER_WAIT_MS = 30_000

/** What the controller needs of the signed-in app; `null` while nobody is signed in. */
export type CallKitContext = {
  /** The workspace the app shows. */
  workspaceId: string
  /** Shows another workspace (a call rang in it). */
  selectWorkspace(workspaceId: string): void
  decline(workspaceId: string, callId: string): Promise<void>
  /** Registers the ring token (VoIP on iOS, FCM on Android): its device id, or null when it cannot ring this phone. */
  registerToken(token: string): Promise<string | null>
  /** Removes that device from the server. */
  removeDevice(id: string): Promise<void>
}

type Store = Pick<CallStore, 'get' | 'subscribe' | 'answerCall' | 'declineRing' | 'leaveCall' | 'toggleMute' | 'recheckRings'>

export type CallKitControl = {
  /** Calls ring this phone with the system call screen (CallKit, Core-Telecom). */
  registered(): boolean
  /**
   * Whether the app rings for `ring` itself. Not while the system call screen rings for it here; and when the server
   * pushed it but no call screen came within a few seconds (the push service refused this phone), the app rings after all.
   */
  ringsInApp(ring: { system: boolean; call: { id: string } }): boolean
  setContext(context: CallKitContext | null): void
  /** Before sign-out: the server forgets this phone's ring token, so calls of that account stop ringing it. */
  signOut(): Promise<void>
  stop(): void
}

/**
 * Keeps CallKit and the call store the same. CallKit's actions (answer, hang up, mute, hold) become store actions, and
 * every call the store joins becomes a CallKit call, so its audio goes on in the background and a phone call holds it.
 */
/** How long the app waits for the system call screen of a ring the server pushed before it rings itself. */
const RING_GRACE_MS = 4_000

export function createCallKit(native: CallKitNative, store: Store, { ringGraceMs = RING_GRACE_MS } = {}): CallKitControl {
  let context: CallKitContext | null = null
  let registered = false
  /** This phone's VoIP device on the server. */
  let deviceId: string | null = null
  let token: string | null = null
  /** Events that need a signed-in app, kept until there is one. */
  let waiting: CallKitEvent[] = []
  /** A call answered on the call screen, joined once its workspace shows (`at`: when it was answered). */
  let answering: (RingPayload & { at: number }) | null = null
  /** Answered calls hung up while their join was on its way: left as soon as it is. */
  const cancelled = new Set<string>()
  /** The workspace asked for, for that answer. */
  let selecting: string | null = null
  /** The call CallKit has now, and what it was last told of it. */
  let current: string | null = null
  let connected = false
  let muted: boolean | null = null
  /** Calls CallKit already knows (answered there): the app does not start them again. */
  const known = new Set<string>()
  /** Calls CallKit ended: the app does not end them there again. */
  const endedThere = new Set<string>()
  /** The microphone was muted for a hold, and comes back after it. */
  let mutedForHold = false
  /** Rings the system call screen showed here, and when the app first heard of the others. */
  const rangHere = new Set<string>()
  const heard = new Map<string, number>()

  const register = async () => {
    if (!context || !token) return
    deviceId = await context.registerToken(token).catch(() => null)
    registered = deviceId !== null
  }

  const answer = () => {
    const ring = answering
    if (!ring || !context) return
    // The app took too long to show the call's workspace (signed out, no network): the call screen ends.
    if (Date.now() - ring.at > ANSWER_WAIT_MS) {
      answering = null
      native.endCall(ring.call_id)
      return
    }
    if (context.workspaceId !== ring.workspace_id) {
      if (selecting !== ring.workspace_id) context.selectWorkspace(ring.workspace_id)
      selecting = ring.workspace_id
      return
    }
    selecting = null
    // Joined once the store has this workspace's calls.
    if (store.get().workspaceId !== ring.workspace_id) return
    answering = null
    known.add(ring.call_id)
    store.answerCall(ring.call_id, ring.conversation_id, { video: false }).then(
      () => {
        if (cancelled.delete(ring.call_id)) void store.leaveCall()
      },
      (error: unknown) => {
        console.warn('[callkit] answer failed', error)
        cancelled.delete(ring.call_id)
        native.endCall(ring.call_id)
        known.delete(ring.call_id)
      },
    )
  }

  const hangUp = (callId: string, payload: RingPayload | undefined) => {
    endedThere.add(callId)
    if (answering?.call_id === callId) answering = null
    const state = store.get()
    const ring = state.calls.ringing[callId]
    if (state.active?.callId === callId && state.active.state !== 'ended') void store.leaveCall()
    // Answered, and the join is on its way: leave once it is in.
    else if (known.has(callId)) cancelled.add(callId)
    else if (ring) void store.declineRing(callId, (id) => context?.decline(ring.workspaceId, id) ?? Promise.resolve())
    else if (payload && context) void context.decline(payload.workspace_id, callId).catch(() => {})
  }

  const handle = (event: CallKitEvent) => {
    if (event.type === 'token') {
      token = event.token
      void register()
      return
    }
    if (event.type === 'ring') {
      rangHere.add(event.callId)
      return
    }
    if (event.type === 'audio') return
    if (!context) {
      waiting.push(event)
      return
    }
    const active = store.get().active
    switch (event.type) {
      case 'answer':
        answering = { ...event.payload, at: Date.now() }
        answer()
        return
      case 'end':
        hangUp(event.callId, event.payload)
        return
      case 'mute':
        if (active?.callId === event.callId && active.local.muted !== event.muted) {
          muted = event.muted
          store.toggleMute()
        }
        return
      case 'hold':
        if (!active || active.callId !== event.callId) return
        if (event.held && !active.local.muted) {
          mutedForHold = true
          store.toggleMute()
        } else if (!event.held && mutedForHold) {
          mutedForHold = false
          if (active.local.muted) store.toggleMute()
        }
        return
      case 'reset':
        answering = null
        if (active && active.state !== 'ended') void store.leaveCall()
    }
  }

  // The store's call, told to CallKit.
  const sync = () => {
    const active = store.get().active
    const live = active && active.state !== 'ended' && active.callId ? active : null
    if (current && live?.callId !== current) {
      if (!endedThere.has(current)) native.endCall(current)
      known.delete(current)
      current = null
    }
    if (live && current === null) {
      current = live.callId!
      connected = false
      muted = live.local.muted
      if (!known.has(current)) native.startCall(current, 'Orbit call', live.local.camera)
    }
    if (live && current) {
      if (live.state === 'joined' && !connected) {
        connected = true
        native.reportConnected(current)
      }
      if (live.local.muted !== muted) {
        muted = live.local.muted
        native.setMuted(current, muted)
      }
    }
    answer()
  }

  const stopListening = native.listen(handle)
  const stopSync = store.subscribe(sync)
  void native.voipToken().then((value) => {
    if (value && !token) handle({ type: 'token', token: value })
  })

  return {
    registered: () => registered,
    ringsInApp(ring) {
      if (!ring.system || !registered) return true
      const id = ring.call.id
      if (rangHere.has(id)) return false
      const now = Date.now()
      const since = heard.get(id)
      if (since === undefined) {
        heard.set(id, now)
        setTimeout(() => store.recheckRings(), ringGraceMs + 10)
        return false
      }
      return now - since >= ringGraceMs
    },
    setContext(next) {
      const signedIn = context !== null
      context = next
      if (!next) {
        registered = false
        return
      }
      if (!signedIn) void register()
      const events = waiting
      waiting = []
      for (const event of events) handle(event)
      answer()
    },
    async signOut() {
      const id = deviceId
      deviceId = null
      registered = false
      if (id && context) await context.removeDevice(id)
    },
    stop() {
      stopListening()
      stopSync()
    },
  }
}
