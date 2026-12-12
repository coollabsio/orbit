/** The user's Home layout and start page (saved on the server, shared with the web), and this device's own start page. */
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useSyncExternalStore } from 'react'
import { Alert } from 'react-native'

import { homeLayout, saveHomeLayout } from '../data/account-api'
import { DEFAULT_HOME_LAYOUT, type HomeLayout, sectionsToSave } from '../data/home-layout'
import { keys } from '../data/keys'
import { useOrbit } from '../orbit-context'
import { errorMessage } from '../session-context'
import { storage } from '../storage'

/** Home changes at once; a refused save puts the old layout back, unless a newer edit has replaced it.
 *  Each save sends the whole layout, so saves run one at a time in order: an older PUT cannot overwrite a newer one. */
export function useHomeLayout() {
  const { client } = useOrbit()
  const queryClient = useQueryClient()
  const query = useQuery({ queryKey: keys.homeLayout, queryFn: () => homeLayout(client), staleTime: 60_000 })
  const mutation = useMutation<unknown, Error, HomeLayout, { previous: HomeLayout | undefined; shown: HomeLayout }>({
    mutationKey: keys.homeLayout,
    mutationFn: (next) => saveHomeLayout(client, next),
    onMutate: async (next) => {
      await queryClient.cancelQueries({ queryKey: keys.homeLayout })
      const previous = queryClient.getQueryData<HomeLayout>(keys.homeLayout)
      return { previous, shown: queryClient.setQueryData<HomeLayout>(keys.homeLayout, next)! }
    },
    onError: (error, _next, context) => {
      // Only while Home still shows this save: a newer save, or a sign-out that cleared the cache, keeps its state
      if (context && queryClient.getQueryData(keys.homeLayout) === context.shown) {
        queryClient.setQueryData(keys.homeLayout, context.previous ?? DEFAULT_HOME_LAYOUT)
      }
      Alert.alert('Could not save the Home layout', errorMessage(error))
    },
    // The last save to end reads the server's layout, so saves that end out of order cannot leave an old one
    onSettled: () => {
      if (queryClient.isMutating({ mutationKey: keys.homeLayout }) === 1) {
        void queryClient.invalidateQueries({ queryKey: keys.homeLayout })
      }
    },
  })
  // data stays after a failed refetch, so `loaded` is not `isSuccess`
  const loaded = query.data !== undefined
  const save = (next: HomeLayout) => {
    if (loaded) mutation.mutate({ ...next, sections: sectionsToSave(next.sections) })
  }
  return { query, layout: query.data ?? DEFAULT_HOME_LAYOUT, loaded, failed: !loaded && query.isError, retry: () => void query.refetch(), save }
}

const DEVICE_START_KEY = 'orbit.startPage'
/** `undefined` until the device storage is read; `null` follows the user's choice. */
let deviceStart: string | null | undefined
let reading = false
const listeners = new Set<() => void>()

const subscribe = (listener: () => void) => {
  listeners.add(listener)
  if (!reading) {
    reading = true
    void storage.get(DEVICE_START_KEY).then(
      (stored) => {
        if (deviceStart !== undefined) return // a choice made before the read ends wins
        deviceStart = stored
        listeners.forEach((each) => each())
      },
      () => {
        deviceStart ??= null
        listeners.forEach((each) => each())
      },
    )
  }
  return () => void listeners.delete(listener)
}

/** This device's own start page, which wins over the user's. */
export function useDeviceStartPage(): string | null | undefined {
  return useSyncExternalStore(subscribe, () => deviceStart)
}

export function setDeviceStartPage(page: string | null) {
  deviceStart = page
  listeners.forEach((each) => each())
  void (page === null ? storage.remove(DEVICE_START_KEY) : storage.set(DEVICE_START_KEY, page)).catch(() => {})
}
