import { createContext, useContext } from 'react'

/** The place in the app sidebar for a page's own list. Set only while the desktop sidebar is open and has room. */
export const SidebarSlotContext = createContext<HTMLElement | null>(null)

/** Pages with their own list (the page tree, the conversations, the mail folders): on desktop it moves into the app sidebar. */
export function hostsPageList(pathname: string): boolean {
  return /^\/(docs|chat|mail|drive)(\/|$)/.test(pathname)
}

/** On a phone, docs and chat show their list as the page itself; the mail folders and Drive's list have no room there, so the drawer holds them. */
export function drawerHostsPageList(pathname: string): boolean {
  return /^\/(mail|drive)(\/|$)/.test(pathname)
}

/** The page's list shows in the app sidebar, not beside it. */
export function useInAppSidebar(): boolean {
  return useContext(SidebarSlotContext) !== null
}
