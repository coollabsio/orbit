import type { CallLoop, CallSoundPlayer } from '@orbit/calls/sounds'
import type { CallKitNative } from '../../modules/orbit-callkit'
import { SOUND_FILES } from './soundFiles'

export type NativeSoundDeps = {
  /** The call module, which has the sound files; null in a build without it. */
  module: Pick<CallKitNative, 'playSound' | 'startLoop' | 'stopLoop'> | null
  vibrate(on: boolean): void
  /** The phone's own ringtone, for a build without the module. */
  systemRing(on: boolean): void
}

/** The call sounds on the phone: Orbit's sound files through the call module. A ring also vibrates. */
export function nativeCallSounds({ module, vibrate, systemRing }: NativeSoundDeps): CallSoundPlayer {
  let current: CallLoop | null = null
  return {
    play(cue) {
      module?.playSound(SOUND_FILES[cue])
    },
    loop(next) {
      const was = current
      current = next
      if (!module) {
        if ((was === 'ring') !== (next === 'ring')) systemRing(next === 'ring')
        return
      }
      if (was === 'ring') vibrate(false)
      if (next) module.startLoop(SOUND_FILES[next], next === 'ring')
      else module.stopLoop()
      if (next === 'ring') vibrate(true)
    },
  }
}
