/** The pure parts of the Drive browsing screens: routes, the list kinds, the row menu and the row subtitle. */
import { ApiProblem } from '@orbit/api/problem'
import type { Drive, DriveItem } from '@orbit/api/generated/types.gen'

import { shortDate } from '../data/format'
import { canEditRole, formatBytes } from './driveLib'
import { driveDisplayName } from './shareLib'

export type ListKind = 'shared' | 'recent' | 'starred' | 'trash' | 'search'

const KINDS: readonly ListKind[] = ['shared', 'recent', 'starred', 'trash', 'search']

export const LIST_TITLES: Record<ListKind, string> = { shared: 'Shared with me', recent: 'Recent', starred: 'Starred', trash: 'Trash', search: 'Search' }

export const parseListKind = (value: string | string[] | undefined): ListKind | null => {
  const text = Array.isArray(value) ? value[0] : value
  return KINDS.find((kind) => kind === text) ?? null
}

/** `driveId` is the drive whose trash opens; without it the trash is My Drive's. */
export const listHref = (kind: ListKind, driveId?: string) => `/drive/list/${kind}${driveId ? `?driveId=${encodeURIComponent(driveId)}` : ''}`

/** A file opens in the viewer, a folder in the browser (the web's `/drive/file/:id` and `/drive/folder/:id`). */
export const itemHref = (item: { id: string; kind: string }) => `/drive/${item.kind === 'folder' ? 'folder' : 'file'}/${item.id}`

/** The route of the share screen: the seam for the share sheet (it is not built by the browsing screens). */
export const SHARE_HREF = (itemId: string) => `/drive/share/${itemId}`

/** Share from the open viewer: a screen inside its modal (`SHARE_HREF` is in the tabs, under the modal). */
export const FILE_SHARE_HREF = (itemId: string) => `/drive/file/${itemId}/share`

export type ItemAction = 'open' | 'share' | 'rename' | 'move' | 'star' | 'trash' | 'restore' | 'deleteForever' | 'remove'

/**
 * The entries of a row's long-press menu (the web's `ItemMenu`): a trashed item restores or goes for good, a failed
 * upload is removed, an upload still processing has no menu.
 */
export function itemActions(item: { status: string; role: string | null }, { inTrash }: { inTrash: boolean }): ItemAction[] {
  if (inTrash) return ['restore', 'deleteForever']
  if (item.status === 'failed') return ['remove']
  if (item.status !== 'ready') return []
  const edit = canEditRole(item.role)
  return ['open', 'share', ...(edit ? (['rename', 'move'] as const) : []), 'star', ...(edit ? (['trash'] as const) : [])]
}

/** The second line of a row: when it changed and how big it is, or its upload state. */
export function itemSubtitle(item: { kind: string; status: string; byte_size: number; updated_at: string }): string {
  if (item.status === 'processing') return 'Processing…'
  if (item.status === 'failed') return 'Upload failed'
  const when = shortDate(item.updated_at)
  return item.kind === 'folder' ? when : `${when} · ${formatBytes(item.byte_size)}`
}

/** The settings of a shared drive (a screen of the share and settings work). */
export const SETTINGS_HREF = (driveId: string) => `/drive/settings/${driveId}`

/**
 * A query has nothing good to show (the web's `loadFailed`): it failed with no data, or the server refused it (the item
 * is gone). A refetch that only lost the connection keeps what is on the screen.
 */
export const loadFailed = (query: { data: unknown; isError: boolean; error: unknown }): boolean =>
  query.isError && (query.data === undefined || (query.error instanceof ApiProblem && query.error.status < 500))

/**
 * What the app calls the drive of an item. A drive missing from the caller's list is one they only reach through a share
 * (another member's My Drive, or a shared drive they are not in).
 */
export function driveLabel(drives: Drive[] | undefined, driveId: string | undefined): string {
  if (!drives) return 'Drive'
  const drive = drives.find((candidate) => candidate.id === driveId)
  return drive ? driveDisplayName(drive) : 'Shared with me'
}

/** Who owns an item. In a drive that is not in the caller's list, the person who added the item stands in for the owner. */
export function ownerName(drives: Drive[] | undefined, members: { user_id: string; display_name: string }[] | undefined, item: Pick<DriveItem, 'drive_id' | 'created_by'>): string {
  const drive = drives?.find((candidate) => candidate.id === item.drive_id)
  if (drive && drive.kind !== 'personal') return driveDisplayName(drive)
  const userId = drive ? drive.owner_user_id : item.created_by
  return members?.find((member) => member.user_id === userId)?.display_name ?? ''
}
