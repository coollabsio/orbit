/**
 * The sounds of a call, like Discord's but Orbit's own: joining and leaving, others coming and going, mute and deafen,
 * reconnecting, and the two rings. Each sound is a few notes, defined once here: the browser plays them with Web Audio,
 * and the app plays WAV files rendered from them (`apps/mobile/scripts/render-call-sounds.ts`).
 */

import type { CallStoreState } from './store'

export type CallCue = 'join' | 'leave' | 'peerJoin' | 'peerLeave' | 'mute' | 'unmute' | 'deafen' | 'undeafen' | 'reconnecting'
/** `ring`: a call rings for the user. `ringback`: the user waits in a call while the people they called still ring. */
export type CallLoop = 'ring' | 'ringback'
export type CallSoundName = CallCue | CallLoop

/** `[frequency, startSeconds, durationSeconds, endFrequency?]`: an end frequency glides the pitch over the note. */
export type Note = readonly [frequency: number, start: number, duration: number, endFrequency?: number]

export type CallSound = {
  wave: 'sine' | 'triangle'
  /** Loudness against the other sounds (1 = a cue). */
  gain: number
  notes: readonly Note[]
  /** A loop starts again after this many seconds. */
  period?: number
}

const C5 = 523.25
const D5 = 587.33
const E5 = 659.25
const F5 = 698.46
const G5 = 783.99
const A5 = 880
const B5 = 987.77
const D6 = 1174.66
const D4 = 293.66
const G4 = 392
const A4 = 440
const CS5 = 554.37

/**
 * One family: soft sines for people (rising when someone comes, falling when someone goes), short triangle glides for
 * switches (falling when something turns off), and a bright three-note figure for the ring.
 */
export const CALL_SOUNDS: Record<CallSoundName, CallSound> = {
  join: { wave: 'sine', gain: 1, notes: [[C5, 0, 0.14], [E5, 0.07, 0.16], [G5, 0.14, 0.38]] },
  leave: { wave: 'sine', gain: 1, notes: [[G5, 0, 0.14], [E5, 0.07, 0.16], [C5, 0.14, 0.4, 500]] },
  peerJoin: { wave: 'sine', gain: 0.8, notes: [[D5, 0, 0.12], [A5, 0.08, 0.3]] },
  peerLeave: { wave: 'sine', gain: 0.8, notes: [[A5, 0, 0.12], [D5, 0.08, 0.32]] },
  mute: { wave: 'triangle', gain: 0.9, notes: [[F5, 0, 0.11, C5]] },
  unmute: { wave: 'triangle', gain: 0.9, notes: [[C5, 0, 0.11, F5]] },
  deafen: { wave: 'triangle', gain: 0.9, notes: [[D5, 0, 0.09, A4], [G4, 0.1, 0.18, D4]] },
  undeafen: { wave: 'triangle', gain: 0.9, notes: [[D4, 0, 0.09, G4], [A4, 0.1, 0.18, D5]] },
  reconnecting: { wave: 'sine', gain: 0.8, notes: [[A4, 0, 0.22], [G4, 0.26, 0.34]] },
  ring: {
    wave: 'sine',
    gain: 1.2,
    period: 2.4,
    notes: [[G5, 0, 0.18], [B5, 0.12, 0.18], [D6, 0.24, 0.42], [G5, 0.7, 0.18], [B5, 0.82, 0.18], [D6, 0.94, 0.52]],
  },
  ringback: { wave: 'sine', gain: 0.6, period: 3, notes: [[A4, 0, 1], [CS5, 0, 1]] },
}

/** What the sounds follow, read from the call store. */
export type SoundState = {
  /** The call this client is in (joined or reconnecting), else null. */
  call: string | null
  reconnecting: boolean
  /** The other participants of the call. */
  others: readonly string[]
  muted: boolean
  deafened: boolean
  /** A call rings here. */
  ringing: boolean
  /** Alone in the call while an invite still rings. */
  waiting: boolean
}

export function soundState(state: CallStoreState): SoundState {
  const active = state.active
  const live = active && active.callId && (active.state === 'joined' || active.state === 'reconnecting') ? active : null
  const others = live?.call?.participants.filter((participant) => participant.id !== live.participantId).map((participant) => participant.id) ?? []
  return {
    call: live?.callId ?? null,
    reconnecting: live?.state === 'reconnecting',
    others,
    muted: live?.local.muted ?? false,
    deafened: live?.local.deafened ?? false,
    ringing: state.ringing,
    waiting: live?.state === 'joined' && others.length === 0 && (live.call?.invites.some((invite) => invite.state === 'ringing') ?? false),
  }
}

/** The cues of one change. */
export function callCues(before: SoundState, after: SoundState): CallCue[] {
  if (!after.call) return before.call ? ['leave'] : []
  if (before.call !== after.call) return ['join']
  if (before.reconnecting !== after.reconnecting) return after.reconnecting ? ['reconnecting'] : ['join']
  const cues: CallCue[] = []
  // While the call reconnects, the list of people is not to be trusted.
  if (!after.reconnecting) {
    if (after.others.some((id) => !before.others.includes(id))) cues.push('peerJoin')
    if (before.others.some((id) => !after.others.includes(id))) cues.push('peerLeave')
  }
  // Deafen also mutes: one sound for both.
  if (before.deafened !== after.deafened) cues.push(after.deafened ? 'deafen' : 'undeafen')
  else if (before.muted !== after.muted) cues.push(after.muted ? 'mute' : 'unmute')
  return cues
}

export function callLoop(state: SoundState): CallLoop | null {
  if (state.ringing) return 'ring'
  return state.waiting ? 'ringback' : null
}

export interface CallSoundPlayer {
  play(cue: CallCue): void
  /** Starts this loop (stopping another one), or stops the loop with null. */
  loop(loop: CallLoop | null): void
}

type Watchable = { get(): CallStoreState; subscribe(listener: () => void): () => void }

/**
 * Plays the sounds of a call store's changes. With call sounds off (`enabled`), only an incoming call still rings: a
 * missed call is worse than a sound the user did not want.
 */
export function watchCallSounds(store: Watchable, player: CallSoundPlayer, enabled: () => boolean): () => void {
  let before = soundState(store.get())
  let loop: CallLoop | null = null
  const update = (after: SoundState) => {
    const on = enabled()
    if (on) for (const cue of callCues(before, after)) player.play(cue)
    before = after
    const next = callLoop(after)
    const wanted = next === 'ringback' && !on ? null : next
    if (wanted !== loop) {
      loop = wanted
      player.loop(wanted)
    }
  }
  update(before)
  const unsubscribe = store.subscribe(() => update(soundState(store.get())))
  return () => {
    unsubscribe()
    if (loop) player.loop(null)
    loop = null
  }
}

/** The attack of each note, as Web Audio plays it: a linear rise, then an exponential fall to the note's end. */
export const ATTACK_SECONDS = 0.01
/** The fall ends at this gain (an exponential ramp cannot reach 0). */
export const FLOOR_GAIN = 1e-4
/** A rendered note at gain 1 peaks here, so the notes that overlap stay under full scale. */
const RENDER_PEAK = 0.45

/** The samples of a sound (one period of a loop), from -1 to 1. The same envelope and glides as the Web Audio player. */
export function renderSound(sound: CallSound, rate: number): Float32Array {
  const end = Math.max(...sound.notes.map(([, start, duration]) => start + duration))
  const length = sound.period !== undefined ? Math.round(sound.period * rate) : Math.ceil(end * rate - 1e-6)
  const samples = new Float32Array(length)
  const peak = RENDER_PEAK * sound.gain
  for (const [frequency, start, duration, endFrequency] of sound.notes) {
    const first = Math.round(start * rate)
    const count = Math.min(length - first, Math.ceil(duration * rate - 1e-6))
    let phase = 0
    for (let index = 0; index < count; index++) {
      const time = index / rate
      const gain = time < ATTACK_SECONDS ? (peak * time) / ATTACK_SECONDS : peak * (FLOOR_GAIN / peak) ** ((time - ATTACK_SECONDS) / (duration - ATTACK_SECONDS))
      const pitch = endFrequency ? frequency * (endFrequency / frequency) ** (time / duration) : frequency
      samples[first + index]! += gain * wave(sound.wave, phase)
      phase = (phase + pitch / rate) % 1
    }
  }
  for (let index = 0; index < length; index++) samples[index] = Math.max(-1, Math.min(1, samples[index]!))
  return samples
}

/** `phase` in cycles, 0..1. */
function wave(shape: CallSound['wave'], phase: number): number {
  if (shape === 'sine') return Math.sin(2 * Math.PI * phase)
  return phase < 0.25 ? 4 * phase : phase < 0.75 ? 2 - 4 * phase : 4 * phase - 4
}

/** A 16-bit mono PCM WAV file. */
export function wav(samples: Float32Array, rate: number): Uint8Array {
  const file = new Uint8Array(44 + samples.length * 2)
  const view = new DataView(file.buffer)
  const text = (offset: number, value: string) => {
    for (let index = 0; index < value.length; index++) file[offset + index] = value.charCodeAt(index)
  }
  text(0, 'RIFF')
  view.setUint32(4, 36 + samples.length * 2, true)
  text(8, 'WAVEfmt ')
  view.setUint32(16, 16, true)
  view.setUint16(20, 1, true)
  view.setUint16(22, 1, true)
  view.setUint32(24, rate, true)
  view.setUint32(28, rate * 2, true)
  view.setUint16(32, 2, true)
  view.setUint16(34, 16, true)
  text(36, 'data')
  view.setUint32(40, samples.length * 2, true)
  samples.forEach((sample, index) => view.setInt16(44 + index * 2, Math.round(Math.max(-1, Math.min(1, sample)) * 32767), true))
  return file
}
