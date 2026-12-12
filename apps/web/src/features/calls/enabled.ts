import { useAuthOptions } from '@/features/auth/api'

/** Calls are on for this Orbit server (Admin → Calls). Off, and until the options load: no call buttons or call settings. */
export function useCallsEnabled(): boolean {
  return useAuthOptions().data?.calls_enabled === true
}
