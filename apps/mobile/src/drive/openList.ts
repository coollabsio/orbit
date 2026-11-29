import type { DriveItem } from '@orbit/api/generated/types.gen'

export const isReadyFile = (item: DriveItem) => item.kind === 'file' && item.status === 'ready'

let last: DriveItem[] = []

/** The list a file was opened from: its ready files, in its order (the web puts them in the router state). */
export const rememberList = (items: DriveItem[]) => {
  last = items.filter(isReadyFile)
}

/** The files the viewer walks from `itemId`; `null` when the last opened list does not have it (a link). */
export const openList = (itemId: string): DriveItem[] | null => (last.some((item) => item.id === itemId) ? last : null)
