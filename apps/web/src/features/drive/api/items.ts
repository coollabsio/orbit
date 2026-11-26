import { queryOptions, useInfiniteQuery, useMutation, useQuery } from '@tanstack/react-query'
import { apiClient } from '@/api/client'
import {
  copyDriveItem,
  createDriveFolder,
  deleteDriveItem,
  getDriveItem,
  listDriveItems,
  listDriveRecent,
  listDriveSharedWithMe,
  listDriveStarred,
  listDriveTrash,
  moveDriveItems,
  renameDriveItem,
  restoreDriveItem,
  searchDrive,
  starDriveItem,
  trashDriveItems,
  unstarDriveItem,
  viewDriveItem,
} from '@orbit/api/generated/sdk.gen'
import type { DriveCopyBody, DriveCreateFolderBody, DriveHitPage, DriveItem, DriveItemList, DriveItemPage, DriveItemView, DriveMoveBody } from '@orbit/api/generated/types.gen'
import { queryKeys } from '@/api/queryKeys'
import { required, useInvalidateDrive } from './shared'

export type DriveSortKey = 'name' | 'modified' | 'size'
export type DriveSort = { sort: DriveSortKey; desc: boolean }

/** Folders come first; the default listing is by name. */
export const DEFAULT_SORT: DriveSort = { sort: 'name', desc: false }
const PAGE_SIZE = 100

/** One folder (`parentId` null: the drive root), a page at a time. Pages are `{ items, next_cursor }`. */
export function useChildren(workspaceId: string, driveId: string | undefined, parentId: string | null, sort: DriveSort = DEFAULT_SORT, enabled = true) {
  return useInfiniteQuery({
    queryKey: queryKeys.drive.children(workspaceId, driveId ?? '', parentId, sort),
    queryFn: async ({ pageParam }): Promise<DriveItemPage> => {
      const { data } = await listDriveItems({
        client: apiClient,
        path: { workspace_id: workspaceId, drive_id: driveId ?? '' },
        query: { ...(parentId ? { parent_id: parentId } : {}), ...(pageParam ? { cursor: pageParam } : {}), sort: sort.sort, desc: sort.desc, limit: PAGE_SIZE },
        throwOnError: true,
      })
      return required(data, 'Folder response was empty.')
    },
    initialPageParam: '' as string,
    getNextPageParam: (last) => last.next_cursor ?? undefined,
    enabled: enabled && Boolean(driveId),
  })
}

/** An item with its breadcrumb path, the caller's role and whether they starred it. */
export function driveItemQuery(workspaceId: string, itemId: string) {
  return queryOptions({
    queryKey: queryKeys.drive.item(workspaceId, itemId),
    queryFn: async (): Promise<DriveItemView> => {
      const { data } = await getDriveItem({ client: apiClient, path: { workspace_id: workspaceId, item_id: itemId }, throwOnError: true })
      return required(data, 'Item response was empty.')
    },
    retry: false,
  })
}

export function useItem(workspaceId: string, itemId: string | undefined) {
  return useQuery({ ...driveItemQuery(workspaceId, itemId ?? ''), enabled: Boolean(itemId) })
}

/** Search by name; runs once the query has text. */
export function useSearch(workspaceId: string, q: string, enabled = true) {
  const text = q.trim()
  return useQuery({
    queryKey: queryKeys.drive.search(workspaceId, text),
    queryFn: async (): Promise<DriveHitPage> => {
      const { data } = await searchDrive({ client: apiClient, path: { workspace_id: workspaceId }, query: { q: text }, throwOnError: true })
      return required(data, 'Search response was empty.')
    },
    enabled: enabled && text.length > 0,
  })
}

export function useRecent(workspaceId: string, enabled = true) {
  return useQuery({
    queryKey: queryKeys.drive.recent(workspaceId),
    queryFn: async (): Promise<DriveHitPage> => {
      const { data } = await listDriveRecent({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })
      return required(data, 'Recent response was empty.')
    },
    enabled,
  })
}

export function useStarred(workspaceId: string, enabled = true) {
  return useQuery({
    queryKey: queryKeys.drive.starred(workspaceId),
    queryFn: async (): Promise<DriveHitPage> => {
      const { data } = await listDriveStarred({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })
      return required(data, 'Starred response was empty.')
    },
    enabled,
  })
}

/** Items other members shared with the caller, a page at a time. */
export function useSharedWithMe(workspaceId: string, enabled = true) {
  return useInfiniteQuery({
    queryKey: queryKeys.drive.shared(workspaceId),
    queryFn: async ({ pageParam }): Promise<DriveItemPage> => {
      const { data } = await listDriveSharedWithMe({
        client: apiClient,
        path: { workspace_id: workspaceId },
        query: { ...(pageParam ? { cursor: pageParam } : {}), limit: PAGE_SIZE },
        throwOnError: true,
      })
      return required(data, 'Shared response was empty.')
    },
    initialPageParam: '' as string,
    getNextPageParam: (last) => last.next_cursor ?? undefined,
    enabled,
  })
}

/** The trashed items of one drive. */
export function useTrash(workspaceId: string, driveId: string | undefined, enabled = true) {
  return useQuery({
    queryKey: queryKeys.drive.trash(workspaceId, driveId ?? ''),
    queryFn: async (): Promise<DriveItemList> => {
      const { data } = await listDriveTrash({ client: apiClient, path: { workspace_id: workspaceId, drive_id: driveId ?? '' }, throwOnError: true })
      return required(data, 'Trash response was empty.')
    },
    enabled: enabled && Boolean(driveId),
  })
}

export function useCreateFolder(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async (body: DriveCreateFolderBody): Promise<DriveItem> => {
      const { data } = await createDriveFolder({ client: apiClient, path: { workspace_id: workspaceId }, body, throwOnError: true })
      return required(data, 'Create folder response was empty.')
    },
    onSettled: invalidate,
  })
}

/** `version` is the item's version the user saw; a stale one answers 409 `conflict`. */
export function useRename(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async ({ itemId, name, version }: { itemId: string; name: string; version: number }): Promise<DriveItem> => {
      const { data } = await renameDriveItem({
        client: apiClient,
        path: { workspace_id: workspaceId, item_id: itemId },
        body: { name, expected_version: version },
        throwOnError: true,
      })
      return required(data, 'Rename response was empty.')
    },
    onSettled: invalidate,
  })
}

export function useMove(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async (body: DriveMoveBody): Promise<DriveItemList> => {
      const { data } = await moveDriveItems({ client: apiClient, path: { workspace_id: workspaceId }, body, throwOnError: true })
      return required(data, 'Move response was empty.')
    },
    onSettled: invalidate,
  })
}

export function useCopy(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async ({ itemId, ...body }: DriveCopyBody & { itemId: string }): Promise<DriveItem> => {
      const { data } = await copyDriveItem({ client: apiClient, path: { workspace_id: workspaceId, item_id: itemId }, body, throwOnError: true })
      return required(data, 'Copy response was empty.')
    },
    onSettled: invalidate,
  })
}

/** Star (`starred: true`) or unstar an item for the caller. */
export function useStar(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async ({ itemId, starred }: { itemId: string; starred: boolean }) => {
      const path = { workspace_id: workspaceId, item_id: itemId }
      if (starred) await starDriveItem({ client: apiClient, path, throwOnError: true })
      else await unstarDriveItem({ client: apiClient, path, throwOnError: true })
    },
    onSettled: invalidate,
  })
}

export function useTrashItems(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async (itemIds: string[]): Promise<DriveItemList> => {
      const { data } = await trashDriveItems({ client: apiClient, path: { workspace_id: workspaceId }, body: { item_ids: itemIds }, throwOnError: true })
      return required(data, 'Trash response was empty.')
    },
    onSettled: invalidate,
  })
}

export function useRestore(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async (itemId: string): Promise<DriveItem> => {
      const { data } = await restoreDriveItem({ client: apiClient, path: { workspace_id: workspaceId, item_id: itemId }, throwOnError: true })
      return required(data, 'Restore response was empty.')
    },
    onSettled: invalidate,
  })
}

/** Delete a trashed item for good. */
export function useDeleteForever(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async (itemId: string) => {
      await deleteDriveItem({ client: apiClient, path: { workspace_id: workspaceId, item_id: itemId }, throwOnError: true })
    },
    onSettled: invalidate,
  })
}

/** Tells the server the caller opened a file (it feeds Recent). A failure changes nothing for the viewer. */
export function recordView(workspaceId: string, itemId: string): Promise<unknown> {
  return viewDriveItem({ client: apiClient, path: { workspace_id: workspaceId, item_id: itemId } }).catch(() => undefined)
}
