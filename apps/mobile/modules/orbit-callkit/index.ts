import { requireOptionalNativeModule } from 'expo'

/** What a VoIP push carries (see the server's `CallPush`). */
export type RingPayload = {
  call_id: string
  workspace_id: string
  conversation_id: string
  caller: string
  title: string
  video: boolean
}

export type CallKitEvent =
  | { type: 'token'; token: string }
  | { type: 'ring'; callId: string }
  | { type: 'answer'; callId: string; payload: RingPayload }
  | { type: 'end'; callId: string; payload?: RingPayload }
  | { type: 'mute'; callId: string; muted: boolean }
  | { type: 'hold'; callId: string; held: boolean }
  | { type: 'audio'; active: boolean }
  | { type: 'reset' }

/**
 * The system call screen and call pushes: CallKit and VoIP pushes on iOS, Core-Telecom and FCM data messages on
 * Android. `null` where the module does not exist (Expo Go, the web preview). `voipToken` gives the FCM token on
 * Android; `mute` and `audio` events and `setMuted` are iOS only; `keepRunning` (starts the headless task of that name)
 * is Android only.
 */
export interface CallKitNative {
  listen(listener: (event: CallKitEvent) => void): () => void
  voipToken(): Promise<string | null>
  startCall(callId: string, title: string, video: boolean): void
  reportConnected(callId: string): void
  setMuted(callId: string, muted: boolean): void
  endCall(callId: string): void
  keepRunning(task: string): void
  /** Plays a call sound once (a name of `SOUND_FILES`). */
  playSound(name: string): void
  /** Plays a sound again and again until `stopLoop`, in place of another loop. `ring`: an incoming call's ring. */
  startLoop(name: string, ring: boolean): void
  stopLoop(): void
}

type Subscription = { remove(): void }
type Native = {
  addListener(name: string, listener: (body: Record<string, unknown>) => void): Subscription
  voipToken(): Promise<string | null>
  startCall(callId: string, title: string, video: boolean): Promise<void>
  reportConnected(callId: string): Promise<void>
  setMuted(callId: string, muted: boolean): Promise<void>
  endCall(callId: string): Promise<void>
  keepRunning?(task: string): Promise<void>
  // Absent in a build from before the call sounds.
  playSound?(name: string): Promise<void>
  startLoop?(name: string, ring: boolean): Promise<void>
  stopLoop?(): Promise<void>
}

const NAMES = ['token', 'ring', 'answer', 'end', 'mute', 'hold', 'audio', 'reset'] as const

function wrap(native: Native): CallKitNative {
  const quiet = (promise: Promise<void>) => void promise.catch((error: unknown) => console.warn('[callkit]', error))
  return {
    listen(listener) {
      const subscriptions = NAMES.map((name) => native.addListener(name, (body) => listener({ type: name, ...body } as CallKitEvent)))
      return () => subscriptions.forEach((subscription) => subscription.remove())
    },
    voipToken: () => native.voipToken(),
    startCall: (callId, title, video) => quiet(native.startCall(callId, title, video)),
    reportConnected: (callId) => quiet(native.reportConnected(callId)),
    setMuted: (callId, muted) => quiet(native.setMuted(callId, muted)),
    endCall: (callId) => quiet(native.endCall(callId)),
    keepRunning: (task) => {
      if (native.keepRunning) quiet(native.keepRunning(task))
    },
    playSound: (name) => {
      if (native.playSound) quiet(native.playSound(name))
    },
    startLoop: (name, ring) => {
      if (native.startLoop) quiet(native.startLoop(name, ring))
    },
    stopLoop: () => {
      if (native.stopLoop) quiet(native.stopLoop())
    },
  }
}

const native = requireOptionalNativeModule<Native>('OrbitCallKit')

export const callKit: CallKitNative | null = native ? wrap(native) : null
