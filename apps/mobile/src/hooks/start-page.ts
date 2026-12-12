/** The app opens on the start page once per launch, and only when it opens on Home: a link or a notification that
 *  opens another page keeps that page, and a later tap on Home stays on Home. */
import { router, usePathname } from 'expo-router'
import { useEffect } from 'react'

import { START_PAGES, startPageOf, type StartPage } from '../data/home-layout'
import { useDeviceStartPage, useHomeLayout } from './home-layout'

const START_PATHS: Record<StartPage, string> = { home: '/', tasks: '/tasks', docs: '/docs', chat: '/chat', mail: '/mail', inbox: '/activity' }
let decided = false

/** Returns true while the launch on Home waits for the start page, or for the move to it: Home must not show then. */
export function useStartPage(enabled: boolean): boolean {
  const pathname = usePathname()
  const device = useDeviceStartPage()
  const { layout, query } = useHomeLayout()
  const deciding = !decided && enabled && pathname === '/'
  // wait for this device's choice, then for the user's when the device has none
  const waiting = device === undefined || (device === null && query.isPending)
  const start = deciding && !waiting ? startPageOf(device, layout, START_PAGES) : 'home'
  useEffect(() => {
    if (decided) return
    if (!deciding) {
      decided = true
      return
    }
    if (waiting) return
    decided = true
    if (start !== 'home') router.replace(START_PATHS[start] as Parameters<typeof router.replace>[0])
  }, [deciding, waiting, start])
  return deciding && (waiting || start !== 'home')
}
