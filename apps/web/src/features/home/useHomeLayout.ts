import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import { apiClient } from '@/api/client'
import { getHomeLayout, putHomeLayout } from '@orbit/api/generated/sdk.gen'
import { queryKeys } from '@/api/queryKeys'
import { DEFAULT_HOME_LAYOUT, type HomeLayout } from './homeLayout'

/** The signed-in user's Home layout, stored on the server so that it follows the user to every browser and the app.
 *  Until it loads, and if it cannot load, Home shows the default layout. */
export function useHomeLayout() {
  const queryClient = useQueryClient()
  const query = useQuery({
    queryKey: queryKeys.homeLayout,
    queryFn: async (): Promise<HomeLayout> => {
      const { data } = await getHomeLayout({ client: apiClient, throwOnError: true })
      return data ?? DEFAULT_HOME_LAYOUT
    },
    staleTime: 60_000,
  })
  const mutation = useMutation<unknown, Error, HomeLayout, { previous: HomeLayout | undefined }>({
    mutationFn: (layout) => putHomeLayout({ client: apiClient, body: layout, throwOnError: true }),
    // Home changes at once; a refused save puts the old layout back
    onMutate: async (layout) => {
      await queryClient.cancelQueries({ queryKey: queryKeys.homeLayout })
      const previous = queryClient.getQueryData<HomeLayout>(queryKeys.homeLayout)
      queryClient.setQueryData(queryKeys.homeLayout, layout)
      return { previous }
    },
    onError: (_error, _layout, context) => {
      queryClient.setQueryData(queryKeys.homeLayout, context?.previous ?? DEFAULT_HOME_LAYOUT)
      toast.error('Could not save the Home layout. Try again.')
    },
  })
  return { layout: query.data ?? DEFAULT_HOME_LAYOUT, isPending: query.isPending, save: mutation.mutate }
}

const DEVICE_START_KEY = 'orbit:start-page'

function readDeviceStart(): string | null {
  try { return localStorage.getItem(DEVICE_START_KEY) } catch { return null }
}

/** This browser's own start page, which wins over the user's. `null` follows the user's choice. */
export function useDeviceStartPage() {
  const [device, setDevice] = useState(readDeviceStart)
  const set = (page: string | null) => {
    try {
      if (page === null) localStorage.removeItem(DEVICE_START_KEY)
      else localStorage.setItem(DEVICE_START_KEY, page)
    } catch { /* private mode: the choice lasts this page */ }
    setDevice(page)
  }
  return [device, set] as const
}
