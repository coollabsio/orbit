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
  | { type: 'answer'; callId: string; payload: RingPayload }
  | { type: 'end'; callId: string; payload?: RingPayload }
  | { type: 'mute'; callId: string; muted: boolean }
  | { type: 'hold'; callId: string; held: boolean }
  | { type: 'audio'; active: boolean }
  | { type: 'reset' }

/** The system call screen (CallKit) and VoIP pushes; `null` where they do not exist (Android, Expo Go). */
export interface CallKitNative {
  listen(listener: (event: CallKitEvent) => void): () => void
  voipToken(): Promise<string | null>
  startCall(callId: string, title: string, video: boolean): void
  reportConnected(callId: string): void
  fulfilAnswer(callId: string, ok: boolean): void
  setMuted(callId: string, muted: boolean): void
  endCall(callId: string): void
}

type Subscription = { remove(): void }
type Native = {
  addListener(name: string, listener: (body: Record<string, unknown>) => void): Subscription
  voipToken(): Promise<string | null>
  startCall(callId: string, title: string, video: boolean): Promise<void>
  reportConnected(callId: string): Promise<void>
  fulfilAnswer(callId: string, ok: boolean): Promise<void>
  setMuted(callId: string, muted: boolean): Promise<void>
  endCall(callId: string): Promise<void>
}

const NAMES = ['token', 'answer', 'end', 'mute', 'hold', 'audio', 'reset'] as const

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
    fulfilAnswer: (callId, ok) => quiet(native.fulfilAnswer(callId, ok)),
    setMuted: (callId, muted) => quiet(native.setMuted(callId, muted)),
    endCall: (callId) => quiet(native.endCall(callId)),
  }
}

const native = requireOptionalNativeModule<Native>('OrbitCallKit')

export const callKit: CallKitNative | null = native ? wrap(native) : null
