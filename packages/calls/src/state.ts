import type { CallSummary, CallView, CallWire } from './types'

/** The open calls a client knows, by conversation, and the calls that ring for it. */
export type CallsState = {
  calls: Record<string, CallView>
  /** `to`: the user it rings for. `system`: the user's iPhones ring for it through CallKit (VoIP push). */
  ringing: Record<string, { call: CallView; from: string; to: string; workspaceId: string; system: boolean }>
}

export const emptyCalls: CallsState = { calls: {}, ringing: {} }

/** The state from `GET /chat/calls`. */
export function seedCalls(list: CallView[]): CallsState {
  return { calls: Object.fromEntries(list.map((call) => [call.conversation_id, call])), ringing: {} }
}

/** The state after one live frame. A frame that changes nothing returns the same object. */
export function reduceCalls(state: CallsState, wire: CallWire): CallsState {
  switch (wire.type) {
    case 'call.updated': {
      const calls = { ...state.calls, [wire.call.conversation_id]: wire.call }
      // The user's invite rings no more (answered or declined on another device, timed out): the ring ends, even if
      // its stop signal was lost and other invitees still ring.
      const ring = state.ringing[wire.call.id]
      if (ring && !wire.call.invites.some((invite) => invite.user_id === ring.to && invite.state === 'ringing')) {
        const { [wire.call.id]: _done, ...ringing } = state.ringing
        return { calls, ringing }
      }
      return { ...state, calls }
    }
    case 'call.ended': {
      const known = state.calls[wire.conversation_id]?.id === wire.call_id
      if (!known && !state.ringing[wire.call_id]) return state
      const calls = { ...state.calls }
      if (known) delete calls[wire.conversation_id]
      const { [wire.call_id]: _ended, ...ringing } = state.ringing
      return { calls, ringing }
    }
    case 'call.ring':
      return {
        ...state,
        ringing: {
          ...state.ringing,
          [wire.call.id]: { call: wire.call, from: wire.from, to: wire.to, workspaceId: wire.workspace_id, system: wire.system ?? false },
        },
      }
    case 'call.ring.stop': {
      if (!state.ringing[wire.call_id]) return state
      const { [wire.call_id]: _stopped, ...ringing } = state.ringing
      return { ...state, ringing }
    }
    default:
      return state
  }
}

/** The conversations whose open call has someone in it, like the live mark of their rows. */
export function liveConversationIds(state: CallsState): string[] {
  return Object.values(state.calls)
    .filter((call) => call.participants.length > 0)
    .map((call) => call.conversation_id)
}

/** The text of the Chat link's live mark. Absent without a call. */
export function liveCallLabel(titles: readonly string[]): string | undefined {
  if (titles.length === 0) return undefined
  return `${titles.length === 1 ? 'Live call' : 'Live calls'}: ${titles.join(', ')}`
}

/** The text of a call's chat row. `live` is true while the call is open (the row offers Join). */
export function callRowText(summary: CallSummary): { text: string; live: boolean } {
  if (summary.ended_at === null) return { text: 'started a call', live: true }
  if (summary.missed) return { text: 'Missed call', live: false }
  const minutes = Math.max(1, Math.round((summary.ended_at - summary.started_at) / 60_000))
  const people = summary.participant_count === 1 ? '1 person' : `${summary.participant_count} people`
  return { text: `Call · ${minutes} min · ${people}`, live: false }
}
