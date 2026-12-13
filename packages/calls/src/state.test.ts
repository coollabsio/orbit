import { describe, expect, test } from 'bun:test'

import { callRowText, emptyCalls, liveCallLabel, liveConversationIds, reduceCalls, seedCalls } from './state'
import type { CallView } from './types'

function call(id: string, conversation: string, users: string[] = ['u1']): CallView {
  return {
    id,
    conversation_id: conversation,
    started_by: users[0] ?? 'u1',
    started_at: 1_000,
    route: 'p2p',
    sfu_epoch: 0,
    participants: users.map((user, index) => ({
      id: `p-${user}`,
      user_id: user,
      joined_at: 1_000 + index,
      muted: false,
      deafened: false,
      camera: false,
      screen: false,
    })),
    invites: [],
  }
}

describe('reduceCalls', () => {
  test('call.updated adds or replaces the call of its conversation', () => {
    const first = reduceCalls(emptyCalls, { type: 'call.updated', call: call('c1', 'conv') })
    expect(first.calls.conv?.participants).toHaveLength(1)
    const second = reduceCalls(first, { type: 'call.updated', call: call('c1', 'conv', ['u1', 'u2']) })
    expect(second.calls.conv?.participants).toHaveLength(2)
  })

  test('call.ended removes the call and its ring', () => {
    let state = seedCalls([call('c1', 'conv')])
    state = reduceCalls(state, { type: 'call.ring', workspace_id: 'w', call: call('c1', 'conv'), from: 'u1', to: 'me' })
    state = reduceCalls(state, { type: 'call.ended', call_id: 'c1', conversation_id: 'conv' })
    expect(state.calls.conv).toBeUndefined()
    expect(state.ringing.c1).toBeUndefined()
  })

  test('call.ring adds a ring and call.ring.stop removes it', () => {
    const ringing = reduceCalls(emptyCalls, { type: 'call.ring', workspace_id: 'w', call: call('c1', 'dm'), from: 'u1', to: 'me' })
    expect(ringing.ringing.c1?.from).toBe('u1')
    expect(ringing.ringing.c1?.workspaceId).toBe('w')
    const stopped = reduceCalls(ringing, { type: 'call.ring.stop', call_id: 'c1' })
    expect(stopped.ringing.c1).toBeUndefined()
  })

  test('an ended call that was not known changes nothing', () => {
    const state = seedCalls([call('c1', 'conv')])
    expect(reduceCalls(state, { type: 'call.ended', call_id: 'c9', conversation_id: 'other' })).toBe(state)
  })

  test('signals for a device do not change the list', () => {
    const state = seedCalls([call('c1', 'conv')])
    expect(reduceCalls(state, { type: 'call.replaced', call_id: 'c1', participant_id: 'p-u1' })).toBe(state)
    expect(
      reduceCalls(state, {
        type: 'call.signal',
        call_id: 'c1',
        to: 'p-u1',
        signal: { id: 's', from: 'p-u2', kind: 'candidate', payload: '{}' },
      }),
    ).toBe(state)
  })
})

describe('callRowText', () => {
  const base = { call_id: 'c1', started_at: 0, ended_at: null, participant_count: 1, missed: false }

  test('an open call', () => {
    expect(callRowText(base)).toEqual({ text: 'started a call', live: true })
  })

  test('a missed call', () => {
    expect(callRowText({ ...base, ended_at: 30_000, missed: true })).toEqual({ text: 'Missed call', live: false })
  })

  test('an ended call shows its minutes and people', () => {
    expect(callRowText({ ...base, ended_at: 12 * 60_000, participant_count: 3 }).text).toBe('Call · 12 min · 3 people')
    expect(callRowText({ ...base, ended_at: 10_000, participant_count: 1 }).text).toBe('Call · 1 min · 1 person')
  })
})

describe('rings and call updates', () => {
  test('a call update where the user rings no more ends the ring', () => {
    let state = reduceCalls(emptyCalls, { type: 'call.ring', workspace_id: 'w', call: call('c1', 'dm'), from: 'u1', to: 'u2' })
    const answered = { ...call('c1', 'dm', ['u1', 'u2']), invites: [{ user_id: 'u2', state: 'joined' as const }] }
    state = reduceCalls(state, { type: 'call.updated', call: answered })
    expect(state.ringing.c1).toBeUndefined()
  })

  test('a call update while the user still rings keeps the ring', () => {
    let state = reduceCalls(emptyCalls, { type: 'call.ring', workspace_id: 'w', call: call('c1', 'dm'), from: 'u1', to: 'u2' })
    const ringing = { ...call('c1', 'dm', ['u1']), invites: [{ user_id: 'u2', state: 'ringing' as const }] }
    state = reduceCalls(state, { type: 'call.updated', call: ringing })
    expect(state.ringing.c1).toBeDefined()
  })

  test('in a group DM, the ring ends when the user declined elsewhere while others still ring', () => {
    let state = reduceCalls(emptyCalls, { type: 'call.ring', workspace_id: 'w', call: call('c1', 'group'), from: 'u1', to: 'u2' })
    const invites = [
      { user_id: 'u2', state: 'declined' as const },
      { user_id: 'u3', state: 'ringing' as const },
    ]
    state = reduceCalls(state, { type: 'call.updated', call: { ...call('c1', 'group', ['u1']), invites } })
    expect(state.ringing.c1).toBeUndefined()
  })
})

describe('the live mark of the Chat link', () => {
  test('lists the conversations whose call has someone in it', () => {
    expect(liveConversationIds(emptyCalls)).toEqual([])
    expect(liveConversationIds(seedCalls([call('c1', 'a'), call('c2', 'b', []), call('c3', 'c')]))).toEqual(['a', 'c'])
    const ended = reduceCalls(seedCalls([call('c1', 'a')]), { type: 'call.ended', call_id: 'c1', conversation_id: 'a' })
    expect(liveConversationIds(ended)).toEqual([])
  })

  test('names the conversations, and is absent without a call', () => {
    expect(liveCallLabel([])).toBeUndefined()
    expect(liveCallLabel(['#general'])).toBe('Live call: #general')
    expect(liveCallLabel(['#general', 'Ada'])).toBe('Live calls: #general, Ada')
  })
})
