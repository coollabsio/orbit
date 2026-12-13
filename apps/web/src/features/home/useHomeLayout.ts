import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import { apiClient } from '@/api/client'
import { getHomeLayout, putHomeLayout } from '@orbit/api/generated/sdk.gen'
import { queryKeys } from '@/api/queryKeys'
import { DEFAULT_HOME_LAYOUT, sectionsToSave, type HomeLayout } from './homeLayout'

/** The signed-in user's Home layout, stored on the server so that it follows the user to every browser and the app.
 *  Until it loads, and if it cannot load, Home shows the default layout, but `save` does nothing: a save sends the whole
 *  layout, so a save of the default would delete the saved one. */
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
  const mutation = useMutation<unknown, Error, HomeLayout, { previous: HomeLayout | undefined; shown: HomeLayout }>({
    mutationKey: queryKeys.homeLayout,
    mutationFn: (layout) => putHomeLayout({ client: apiClient, body: layout, throwOnError: true }),
    // Home changes at once; a refused save puts the old layout back
    onMutate: async (layout) => {
      await queryClient.cancelQueries({ queryKey: queryKeys.homeLayout })
      const previous = queryClient.getQueryData<HomeLayout>(queryKeys.homeLayout)
      return { previous, shown: queryClient.setQueryData<HomeLayout>(queryKeys.homeLayout, layout)! }
    },
    onError: (_error, _layout, context) => {
      // Only while Home still shows this save: a newer save, or a sign-out that cleared the cache, keeps its state
      if (context && queryClient.getQueryData(queryKeys.homeLayout) === context.shown) {
        queryClient.setQueryData(queryKeys.homeLayout, context.previous ?? DEFAULT_HOME_LAYOUT)
      }
      toast.error('Could not save the Home layout. Try again.')
    },
    // The last save to end reads the server's layout, so saves that end out of order cannot leave an old one
    onSettled: () => {
      if (queryClient.isMutating({ mutationKey: queryKeys.homeLayout }) === 1) {
        void queryClient.invalidateQueries({ queryKey: queryKeys.homeLayout })
      }
    },
  })
  // data stays after a failed refetch, so `loaded` is not `isSuccess`
  const loaded = query.data !== undefined
  const save = (layout: HomeLayout) => {
    if (loaded) mutation.mutate({ ...layout, sections: sectionsToSave(layout.sections) })
  }
  return { layout: query.data ?? DEFAULT_HOME_LAYOUT, isPending: query.isPending, loaded, failed: !loaded && query.isError, retry: () => void query.refetch(), save }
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
