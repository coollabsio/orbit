import { useSyncExternalStore } from 'react'
import type { NoiseMode } from '@orbit/calls/types'

/** The devices and noise filter of calls. They belong to this device, so they live in `localStorage`. */
export type CallPrefs = { noise: NoiseMode; mic?: string; camera?: string; speaker?: string }

export const DEFAULT_CALL_PREFS: CallPrefs = { noise: 'enhanced' }
const STORAGE_KEY = 'orbit:call-prefs'
const NOISE_MODES: NoiseMode[] = ['off', 'standard', 'enhanced']

/** The stored preferences; a value of the wrong type becomes the default. */
export function parseCallPrefs(raw: string | null): CallPrefs {
  let stored: unknown
  try {
    stored = raw ? JSON.parse(raw) : null
  } catch {
    return DEFAULT_CALL_PREFS
  }
  if (!stored || typeof stored !== 'object') return DEFAULT_CALL_PREFS
  const value = stored as Record<string, unknown>
  const prefs: CallPrefs = { noise: NOISE_MODES.includes(value.noise as NoiseMode) ? (value.noise as NoiseMode) : DEFAULT_CALL_PREFS.noise }
  for (const key of ['mic', 'camera', 'speaker'] as const) {
    if (typeof value[key] === 'string' && value[key]) prefs[key] = value[key]
  }
  return prefs
}

const listeners = new Set<() => void>()
let cached: { raw: string | null; prefs: CallPrefs } | null = null

export function readCallPrefs(): CallPrefs {
  const raw = typeof window === 'undefined' ? null : window.localStorage.getItem(STORAGE_KEY)
  if (cached?.raw !== raw) cached = { raw, prefs: parseCallPrefs(raw) }
  return cached.prefs
}

export function writeCallPrefs(change: Partial<CallPrefs>) {
  window.localStorage.setItem(STORAGE_KEY, JSON.stringify({ ...readCallPrefs(), ...change }))
  for (const listener of listeners) listener()
}

export function useCallPrefs(): CallPrefs {
  return useSyncExternalStore(
    (listener) => {
      listeners.add(listener)
      return () => listeners.delete(listener)
    },
    readCallPrefs,
  )
}
