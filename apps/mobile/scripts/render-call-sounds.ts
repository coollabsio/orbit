/**
 * Writes the call sounds of `@orbit/calls/sounds` as WAV files for the app (the browser synthesises them instead).
 * Run after a change to the notes: bun apps/mobile/scripts/render-call-sounds.ts
 */
import { mkdirSync, writeFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { CALL_SOUNDS, renderSound, wav, type CallSoundName } from '@orbit/calls/sounds'
import { SOUND_FILES, SOUND_RATE } from '../src/calls/soundFiles'

const dir = resolve(import.meta.dir, '../modules/orbit-callkit/ios/sounds/raw')
mkdirSync(dir, { recursive: true })
for (const name of Object.keys(CALL_SOUNDS) as CallSoundName[]) {
  const file = wav(renderSound(CALL_SOUNDS[name], SOUND_RATE), SOUND_RATE)
  writeFileSync(resolve(dir, `${SOUND_FILES[name]}.wav`), file)
  console.log(`${SOUND_FILES[name]}.wav ${(file.length / 1024).toFixed(0)} KB`)
}
