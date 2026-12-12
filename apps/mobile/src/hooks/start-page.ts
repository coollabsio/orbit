/** The app opens on the start page once per launch, and only when it opens on Home: a link or a notification that
 *  opens another page keeps that page, and a later tap on Home stays on Home. */
import { router, usePathname } from 'expo-router'
import { useEffect } from 'react'

import { START_PAGES, startPageOf, type StartPage } from '../data/home-layout'
import { useDeviceStartPage, useHomeLayout } from './home-layout'

const START_PATHS: Record<StartPage, string> = { home: '/', tasks: '/tasks', docs: '/docs', chat: '/chat', mail: '/mail', inbox: '/activity' }
let decided = false

export function useStartPage(enabled: boolean) {
  const pathname = usePathname()
  const device = useDeviceStartPage()
  const { layout, query } = useHomeLayout()
  useEffect(() => {
    if (decided) return
    if (!enabled || pathname !== '/') {
      decided = true
      return
    }
    // wait for this device's choice, then for the user's when the device has none
    if (device === undefined || (device === null && query.isPending)) return
    decided = true
    const start = startPageOf(device, layout, START_PAGES)
    if (start !== 'home') router.replace(START_PATHS[start] as Parameters<typeof router.replace>[0])
  }, [enabled, pathname, device, layout, query.isPending])
}
