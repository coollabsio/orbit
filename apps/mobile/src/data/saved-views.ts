/**
 * The web's saved task views (`apps/web/src/features/views/api/views.ts`, `ViewsPage.tsx`): the list, one view, and
 * the sections of the Views page. No React.
 */

import { getView, listViews } from '@orbit/api/generated/sdk.gen'
import type { SavedViewRecord } from '@orbit/api/generated/types.gen'

import type { OrbitClient } from './orbit'
import { DEFAULT_DISPLAY, emptyFilter, type ViewState } from './tasks-filter'

export type SavedView = SavedViewRecord

export async function listSavedViews(client: OrbitClient, workspaceId: string): Promise<SavedView[]> {
  return (await listViews({ client, path: { workspace_id: workspaceId }, throwOnError: true })).data
}

export async function getSavedView(client: OrbitClient, workspaceId: string, viewId: string): Promise<SavedView> {
  return (await getView({ client, path: { workspace_id: workspaceId, view_id: viewId }, throwOnError: true })).data
}

/** The view's filter and display; an unreadable state (`state_error`) reads as an empty filter. */
export function savedViewState(view: Pick<SavedView, 'state'>): ViewState {
  const state = view.state as unknown as ViewState | null
  return state ? { filter: state.filter ?? emptyFilter(), display: { ...DEFAULT_DISPLAY, ...state.display } } : { filter: emptyFilter(), display: DEFAULT_DISPLAY }
}

export type ViewSection = { key: 'favorites' | 'mine' | 'workspace'; label: string; views: SavedView[] }

/** Favorites first (in the user's order), then the user's own views, then the workspace's; a search keeps the matches. */
export function viewSections(views: readonly SavedView[], search: string): ViewSection[] {
  const query = search.trim().toLowerCase()
  const shown = query ? views.filter((view) => `${view.name} ${view.description}`.toLowerCase().includes(query)) : views
  const rest = shown.filter((view) => !view.is_favorite)
  const sections: ViewSection[] = [
    { key: 'favorites', label: 'Favorites', views: favoriteViews(shown) },
    { key: 'mine', label: 'Your views', views: rest.filter((view) => view.visibility === 'personal') },
    { key: 'workspace', label: 'Workspace views', views: rest.filter((view) => view.visibility === 'workspace') },
  ]
  return sections.filter((section) => section.views.length > 0)
}

/** The favorite views in the user's order (the web sidebar's Favorite views). */
export const favoriteViews = (views: readonly SavedView[]) =>
  views.filter((view) => view.is_favorite).sort((a, b) => (a.favorite_position ?? 0) - (b.favorite_position ?? 0))
