import type { CallSoundName } from '@orbit/calls/sounds'

/**
 * The file of each call sound (without `.wav`) in `modules/orbit-callkit/ios/sounds/raw`: the iOS bundle and Android's
 * `res/raw` take them from there. Android resource names allow only lowercase letters, digits and `_`.
 */
export const SOUND_FILES: Record<CallSoundName, string> = {
  join: 'call_join',
  leave: 'call_leave',
  peerJoin: 'call_peer_join',
  peerLeave: 'call_peer_leave',
  mute: 'call_mute',
  unmute: 'call_unmute',
  deafen: 'call_deafen',
  undeafen: 'call_undeafen',
  reconnecting: 'call_reconnecting',
  ring: 'call_ring',
  ringback: 'call_ringback',
}

/** Enough for these tones (the highest note is 1.2 kHz), and small files. */
export const SOUND_RATE = 24_000
