import { expect, test } from 'bun:test'
import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { CALL_SOUNDS, renderSound, wav, type CallSoundName } from '@orbit/calls/sounds'
import { SOUND_FILES, SOUND_RATE } from './soundFiles'

test('the sound files of the app are the call sounds as they are now (run scripts/render-call-sounds.ts)', () => {
  for (const name of Object.keys(CALL_SOUNDS) as CallSoundName[]) {
    const file = readFileSync(resolve(import.meta.dir, '../../modules/orbit-callkit/ios/sounds/raw', `${SOUND_FILES[name]}.wav`))
    expect(new Uint8Array(file)).toEqual(wav(renderSound(CALL_SOUNDS[name], SOUND_RATE), SOUND_RATE))
  }
})

test('each sound file name is a valid Android resource name', () => {
  for (const file of Object.values(SOUND_FILES)) expect(file).toMatch(/^[a-z][a-z0-9_]*$/)
  expect(new Set(Object.values(SOUND_FILES)).size).toBe(Object.keys(CALL_SOUNDS).length)
})
