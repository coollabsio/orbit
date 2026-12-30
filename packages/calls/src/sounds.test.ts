import { describe, expect, test } from 'bun:test'
import { CALL_SOUNDS, callCues, callLoop, renderSound, soundState, watchCallSounds, wav, type CallCue, type CallLoop, type SoundState } from './sounds'
import type { CallStoreState } from './store'
import type { SessionSnapshot } from './session'
import type { CallView } from './types'

const idle: SoundState = { call: null, reconnecting: false, others: [], muted: false, deafened: false, ringing: false, waiting: false }
const inCall: SoundState = { ...idle, call: 'c1', others: ['p2'] }

describe('callCues', () => {
  test('joining a call plays the join sound once, not one for each person already in it', () => {
    expect(callCues(idle, { ...inCall, others: ['p2', 'p3'] })).toEqual(['join'])
  })

  test('the call going away plays the leave sound', () => {
    expect(callCues(inCall, idle)).toEqual(['leave'])
  })

  test('someone coming and someone going play their own sounds', () => {
    expect(callCues(inCall, { ...inCall, others: ['p2', 'p3'] })).toEqual(['peerJoin'])
    expect(callCues(inCall, { ...inCall, others: [] })).toEqual(['peerLeave'])
    expect(callCues(inCall, { ...inCall, others: ['p4'] })).toEqual(['peerJoin', 'peerLeave'])
  })

  test('mute and unmute', () => {
    expect(callCues(inCall, { ...inCall, muted: true })).toEqual(['mute'])
    expect(callCues({ ...inCall, muted: true }, inCall)).toEqual(['unmute'])
  })

  test('deafen plays its own sound, not also the mute it brings', () => {
    expect(callCues(inCall, { ...inCall, deafened: true, muted: true })).toEqual(['deafen'])
    expect(callCues({ ...inCall, deafened: true, muted: true }, inCall)).toEqual(['undeafen'])
  })

  test('losing the server plays the reconnecting sound; coming back plays the join sound', () => {
    expect(callCues(inCall, { ...inCall, reconnecting: true })).toEqual(['reconnecting'])
    expect(callCues({ ...inCall, reconnecting: true }, inCall)).toEqual(['join'])
  })

  test('people seen to come or go while the call reconnects play nothing', () => {
    expect(callCues({ ...inCall, reconnecting: true }, { ...inCall, reconnecting: true, others: [] })).toEqual([])
    expect(callCues({ ...inCall, reconnecting: true }, { ...inCall, others: ['p2', 'p3'] })).toEqual(['join'])
  })

  test('moving to another call plays the join sound only', () => {
    expect(callCues(inCall, { ...inCall, call: 'c2' })).toEqual(['join'])
  })

  test('nothing that changed plays nothing', () => {
    expect(callCues(inCall, { ...inCall })).toEqual([])
    expect(callCues(idle, { ...idle, ringing: true })).toEqual([])
  })
})

describe('callLoop', () => {
  test('a ring here rings; a call whose invited people still ring plays the ringback; else nothing', () => {
    expect(callLoop({ ...idle, ringing: true })).toBe('ring')
    expect(callLoop({ ...inCall, others: [], waiting: true })).toBe('ringback')
    expect(callLoop(inCall)).toBeNull()
  })
})

function participant(id: string) {
  return { id, user_id: `u-${id}`, joined_at: 0, muted: false, deafened: false, camera: false, screen: false }
}

function call(participants: string[], ringing: string[] = []): CallView {
  return {
    id: 'c1',
    conversation_id: 'dm',
    started_by: 'u-me',
    started_at: 0,
    route: 'p2p',
    sfu_epoch: 0,
    participants: participants.map(participant),
    invites: ringing.map((user_id) => ({ user_id, state: 'ringing' as const })),
  }
}

function active(state: SessionSnapshot['state'], view: CallView | null, local: Partial<SessionSnapshot['local']> = {}): SessionSnapshot {
  return {
    state,
    conversationId: 'dm',
    callId: view?.id ?? null,
    participantId: 'me',
    call: view,
    remote: {},
    levels: {},
    stats: {},
    speaking: [],
    local: { muted: false, deafened: false, camera: false, screen: false, cameraStream: null, screenStream: null, ...local },
    level: 'good',
  }
}

function storeState(change: Partial<CallStoreState>): CallStoreState {
  return { workspaceId: 'w1', api: null, calls: { calls: {}, ringing: {} }, session: null, sessionWorkspaceId: null, active: null, expanded: false, ringing: false, ...change }
}

describe('soundState', () => {
  test('a call counts once it is joined, with the others in it and whether invited people still ring', () => {
    expect(soundState(storeState({ active: active('joining', null) }))).toEqual(idle)
    expect(soundState(storeState({ active: active('joined', call(['me'], ['u-bob'])) }))).toEqual({ ...idle, call: 'c1', waiting: true })
    expect(soundState(storeState({ active: active('reconnecting', call(['me', 'p2']), { muted: true }) }))).toEqual({ ...inCall, reconnecting: true, muted: true })
    expect(soundState(storeState({ ringing: true }))).toEqual({ ...idle, ringing: true })
  })

  test('someone who answered stops the ringback, even while another invite still rings', () => {
    expect(soundState(storeState({ active: active('joined', call(['me', 'p2'], ['u-carol'])) })).waiting).toBe(false)
  })
})

function fakeStore(initial: CallStoreState) {
  let state = initial
  const listeners = new Set<() => void>()
  return {
    get: () => state,
    subscribe(listener: () => void) {
      listeners.add(listener)
      return () => void listeners.delete(listener)
    },
    set(change: Partial<CallStoreState>) {
      state = { ...state, ...change }
      for (const listener of listeners) listener()
    },
  }
}

describe('watchCallSounds', () => {
  test('plays the cues of each change and switches the loop only when it changes', () => {
    const store = fakeStore(storeState({}))
    const played: (CallCue | `loop:${CallLoop | 'off'}`)[] = []
    const stop = watchCallSounds(store, { play: (cue) => played.push(cue), loop: (loop) => played.push(`loop:${loop ?? 'off'}`) }, () => true)
    store.set({ ringing: true })
    store.set({ ringing: true })
    store.set({ ringing: false, active: active('joined', call(['me'], ['u-bob'])) })
    store.set({ active: active('joined', call(['me', 'p2'])) })
    store.set({ active: null })
    stop()
    store.set({ ringing: true })
    expect(played).toEqual(['loop:ring', 'join', 'loop:ringback', 'peerJoin', 'loop:off', 'leave'])
  })

  test('with call sounds off, an incoming call still rings and nothing else plays', () => {
    const store = fakeStore(storeState({}))
    const played: string[] = []
    watchCallSounds(store, { play: (cue) => played.push(cue), loop: (loop) => played.push(`loop:${loop ?? 'off'}`) }, () => false)
    store.set({ ringing: true })
    store.set({ ringing: false, active: active('joined', call(['me'], ['u-bob'])) })
    store.set({ active: active('joined', call(['me'], ['u-bob']), { muted: true }) })
    expect(played).toEqual(['loop:ring', 'loop:off'])
  })
})

describe('CALL_SOUNDS', () => {
  test('every sound has notes inside its loop period, and only the two rings loop', () => {
    for (const [name, sound] of Object.entries(CALL_SOUNDS)) {
      expect(sound.notes.length).toBeGreaterThan(0)
      const end = Math.max(...sound.notes.map(([, start, duration]) => start + duration))
      if (sound.period !== undefined) expect(end).toBeLessThanOrEqual(sound.period)
      expect(sound.period !== undefined).toBe(name === 'ring' || name === 'ringback')
    }
  })
})

describe('renderSound', () => {
  test('a note sounds at its pitch and is silent after it ends', () => {
    const rate = 8000
    const samples = renderSound({ wave: 'sine', gain: 1, notes: [[1000, 0, 0.1]] }, rate)
    expect(samples.length).toBe(Math.ceil(0.1 * rate))
    // 1 kHz at 8 kHz: a cycle every 8 samples, so samples 8 apart are close in the steady part.
    expect(Math.abs(samples[200]! - samples[208]!)).toBeLessThan(0.05)
    expect(Math.max(...samples.slice(40, 120).map(Math.abs))).toBeGreaterThan(0.3)
    expect(Math.max(...samples.map(Math.abs))).toBeLessThanOrEqual(1)
  })

  test('a loop renders its whole period, the silence after the notes included', () => {
    const samples = renderSound({ wave: 'sine', gain: 1, notes: [[440, 0, 0.1]], period: 0.5 }, 8000)
    expect(samples.length).toBe(4000)
    expect(Math.max(...samples.slice(1000).map(Math.abs))).toBe(0)
  })
})

describe('wav', () => {
  test('writes a 16-bit mono PCM file', () => {
    const file = wav(new Float32Array([0, 1, -1]), 8000)
    const view = new DataView(file.buffer)
    expect(new TextDecoder().decode(file.slice(0, 4))).toBe('RIFF')
    expect(new TextDecoder().decode(file.slice(8, 16))).toBe('WAVEfmt ')
    expect(view.getUint16(22, true)).toBe(1)
    expect(view.getUint32(24, true)).toBe(8000)
    expect(view.getUint16(34, true)).toBe(16)
    expect(view.getUint32(40, true)).toBe(6)
    expect([view.getInt16(44, true), view.getInt16(46, true), view.getInt16(48, true)]).toEqual([0, 32767, -32767])
  })
})
