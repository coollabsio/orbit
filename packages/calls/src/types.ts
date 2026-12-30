/** The call records and live frames of the Orbit server (`apps/server/src/repositories/chat/calls.rs`). */

export type CallParticipant = {
  id: string
  user_id: string
  joined_at: number
  muted: boolean
  deafened: boolean
  camera: boolean
  screen: boolean
}

export type CallInvite = {
  user_id: string
  state: 'ringing' | 'declined' | 'missed' | 'joined'
}

export type CallView = {
  id: string
  conversation_id: string
  started_by: string
  started_at: number
  /** `p2p`: a mesh; `sfu`: one connection to Orbit's SFU. */
  route: string
  /** Grows each time the call moves to an SFU: devices reconnect to it. */
  sfu_epoch: number
  participants: CallParticipant[]
  invites: CallInvite[]
}

/** `MessageRecord.call`: the call of a chat row. */
export type CallSummary = {
  call_id: string
  started_at: number
  ended_at: number | null
  participant_count: number
  missed: boolean
}

export type CallSignalView = {
  id: string
  from: string
  kind: 'description' | 'candidate'
  /** `null` on the live socket when it is long: read it with `CallApi.signals`. */
  payload: string | null
}

export type IceServer = { urls: string[]; username: string | null; credential: string | null }

export type CallLimits = {
  p2p_limit: number
  camera_max_kbps: number
  screen_max_height: number
  screen_max_fps: number
}

export type CallJoin = {
  call: CallView
  participant_id: string
  ice_servers: IceServer[]
  limits: CallLimits
}

/** Kept chat events about calls (topic `chat`). */
export type CallChatEvent =
  | { type: 'call.updated'; call: CallView }
  | { type: 'call.ended'; call_id: string; conversation_id: string }

/** Unkept signals (topic `call`). */
export type CallSignalWire =
  | {
      type: 'call.ring'
      workspace_id: string
      call: CallView
      from: string
      /** The user it rings for. */
      to: string
      /** The user's iPhones ring through CallKit (VoIP push). */
      system?: boolean
    }
  | { type: 'call.ring.stop'; call_id: string }
  | { type: 'call.signal'; call_id: string; to: string; signal: CallSignalView }
  | { type: 'call.replaced'; call_id: string; participant_id: string }

export type CallWire = CallChatEvent | CallSignalWire

export type CallFlags = Partial<Pick<CallParticipant, 'muted' | 'deafened' | 'camera' | 'screen'>>

/** The HTTP calls a session makes; each app builds it on its own API client. */
export interface CallApi {
  /**
   * `call_id`: come back to the call this device was dropped from (404 when it ended, 409 when the user is in a call
   * on another device). With `answer`: answer that call's ring (404 when it ended; never a new call).
   */
  join(conversationId: string, body: { device_id: string; video: boolean; call_id?: string; answer?: boolean }): Promise<CallJoin>
  /** The open calls of the user's conversations. */
  list(): Promise<CallView[]>
  leave(callId: string, participantId: string): Promise<void>
  patch(callId: string, participantId: string, flags: CallFlags): Promise<void>
  /** Rejects with `{ status: 404 }` when the device is no longer in the call. */
  heartbeat(callId: string, participantId: string): Promise<void>
  signal(callId: string, body: { from: string; to: string; kind: CallSignalView['kind']; payload: string }): Promise<void>
  signals(callId: string, participantId: string, after?: string): Promise<CallSignalView[]>
  /** A signal from this device to the SFU of its call. */
  sfuSignal(callId: string, body: { from: string; kind: CallSignalView['kind']; payload: string }): Promise<void>
}

/** A camera layer the device wants of another participant, through the SFU. */
export type LayerWish = 'h' | 'm' | 'l' | 'off'

export type NoiseMode = 'off' | 'standard' | 'enhanced'
