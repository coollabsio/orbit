import { useSyncExternalStore } from 'react'
import { storage } from '../storage'

/** Belongs to the phone (its speaker, its surroundings), like the browser's sound settings: kept on the device. */
const KEY = 'orbit.callSounds'

let on = true
/** The user switched before the stored choice was read: theirs wins. */
let touched = false
const listeners = new Set<() => void>()

void storage
  .get(KEY)
  .then((stored) => {
    if (!touched && stored === '0') {
      on = false
      for (const listener of listeners) listener()
    }
  })
  .catch((error: unknown) => console.warn('[calls] call sounds setting not read', error))

/** Joining, leaving, the others coming and going, mute and deafen. An incoming call rings either way. */
export const callSoundsOn = () => on

export function setCallSounds(next: boolean) {
  touched = true
  on = next
  for (const listener of listeners) listener()
  void storage.set(KEY, next ? '1' : '0').catch((error: unknown) => console.warn('[calls] call sounds setting not saved', error))
}

function subscribe(listener: () => void) {
  listeners.add(listener)
  return () => void listeners.delete(listener)
}

export function useCallSounds(): [boolean, (on: boolean) => void] {
  return [useSyncExternalStore(subscribe, callSoundsOn), setCallSounds]
}
