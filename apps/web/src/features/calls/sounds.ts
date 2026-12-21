import { CALL_SOUNDS, type CallSoundPlayer } from '@orbit/calls/sounds'
import { getSoundSettings, playNotes } from '@/lib/sounds'

/** The ring of an incoming call does not follow the volume slider: turned low, it would be missed. */
const RING_VOLUME = 0.75

let timer: ReturnType<typeof setInterval> | null = null

/** Call sounds with Web Audio, at the volume of the notification sounds. */
export const browserCallSounds: CallSoundPlayer = {
  play: (cue) => playNotes(CALL_SOUNDS[cue], getSoundSettings().volume),
  loop(loop) {
    if (timer) clearInterval(timer)
    timer = null
    if (!loop) return
    const sound = CALL_SOUNDS[loop]
    const once = () => playNotes(sound, loop === 'ring' ? RING_VOLUME : getSoundSettings().volume)
    once()
    timer = setInterval(once, (sound.period ?? 2) * 1000)
  },
}
