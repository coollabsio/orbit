import { useQuery } from '@tanstack/react-query'
import { orbitAppInfo } from '@/lib/orbitApp'

/** What the Orbit app says about itself (`OrbitApp.Info`), once per page load. Only for pages in the app. */
export function useOrbitAppInfo() {
  return useQuery({ queryKey: ['orbit-app-info'], queryFn: orbitAppInfo, staleTime: Infinity })
}
