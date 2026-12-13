/** The Home sections, in their default order (the web does not show `pages`). The web and the app save one layout:
 *  the same file as `apps/web/src/features/home/homeLayout.ts`. No React. */
export const HOME_SECTIONS = ['overdue', 'week', 'inbox', 'pages', 'docs'] as const
export type HomeSectionId = (typeof HOME_SECTIONS)[number]

export const HOME_SECTION_LABELS: Record<HomeSectionId, string> = {
  overdue: 'Overdue',
  week: 'Due this week',
  inbox: 'Unread in Inbox',
  pages: 'Pages',
  docs: 'Recently updated docs',
}

export type HomeSection = { id: string; hidden: boolean }
export type HomeLayout = { start_page?: string; columns: number; sections: HomeSection[] }

export const DEFAULT_HOME_LAYOUT: HomeLayout = { start_page: 'home', columns: 2, sections: [] }

/** The pages Orbit can open on. Each app maps them to its own paths. */
export const START_PAGES = ['home', 'tasks', 'docs', 'chat', 'mail', 'inbox'] as const
export type StartPage = (typeof START_PAGES)[number]

export const START_PAGE_LABELS: Record<StartPage, string> = {
  home: 'Home',
  tasks: 'Tasks',
  docs: 'Docs',
  chat: 'Chat',
  mail: 'Mail',
  inbox: 'Activity',
}

/** The page to open on: this device's choice when it has one, else the user's. A page this app cannot open is Home. */
export function startPageOf(device: string | null, layout: HomeLayout, available: readonly StartPage[]): StartPage {
  const choice = device ?? layout.start_page ?? 'home'
  return available.find((page) => page === choice) ?? 'home'
}

export function isHomeSectionId(id: string): id is HomeSectionId {
  return (HOME_SECTIONS as readonly string[]).includes(id)
}

/** Every section in display order: the saved ones as saved (an id this app does not know stays, so another app's
 *  choice survives a save), then each known section that the layout does not name, shown, in default order. */
export function resolveSections(layout: HomeLayout): HomeSection[] {
  const named = new Set(layout.sections.map((section) => section.id))
  return [...layout.sections, ...HOME_SECTIONS.filter((id) => !named.has(id)).map((id) => ({ id, hidden: false }))]
}

/** The sections to save: `sections` without its tail of shown, known sections in default order, which resolveSections
 *  adds back in the same place. Thus a save does not name the defaults, and stays in the server's section limit. */
export function sectionsToSave(sections: HomeSection[]): HomeSection[] {
  let end = sections.length
  let next: number = HOME_SECTIONS.length
  while (end > 0) {
    const section = sections[end - 1]!
    const at = (HOME_SECTIONS as readonly string[]).indexOf(section.id)
    if (section.hidden || at < 0 || at >= next) break
    next = at
    end -= 1
  }
  return sections.slice(0, end)
}

/** Moves a section one step up (-1) or down (1) among the sections that `listed` keeps (those this app shows). */
export function moveSection(sections: HomeSection[], id: string, step: -1 | 1, listed: (id: string) => boolean): HomeSection[] {
  const from = sections.findIndex((section) => section.id === id)
  let to = from + step
  while (to >= 0 && to < sections.length && !listed(sections[to]!.id)) to += step
  if (from < 0 || to < 0 || to >= sections.length) return sections
  const next = [...sections]
  ;[next[from], next[to]] = [next[to]!, next[from]!]
  return next
}
