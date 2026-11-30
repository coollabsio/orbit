/**
 * The Drive queries and writes, over `data/drive-api.ts`. The hook names are the web's (`features/drive/api`); each
 * reads its client and workspace from `useOrbit()`. Every write refetches the `['drive', workspaceId]` prefix.
 */
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useEffect } from 'react'
import type { CreateDriveBody, DriveCopyBody, DriveCreateFolderBody, DriveMemberRoleBody, DriveMoveBody, DriveSaveBody, DriveShareRoleBody, DriveTransferToBody, UpdateDriveBody } from '@orbit/api/generated/types.gen'

import * as api from '../data/drive-api'
import { DEFAULT_SORT, type DriveSort, driveKeys } from '../data/drive-api'
import { useOrbit } from '../orbit-context'
import type { DrivePickedFile } from '../drive/driveLib'
import * as queue from '../drive/uploadQueue'

function useInvalidateDrive() {
  const { workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  return () => queryClient.invalidateQueries({ queryKey: driveKeys.all(workspaceId) })
}

// ---- drives

export function useDrives(enabled = true) {
  const { client, workspaceId } = useOrbit()
  return useQuery({ queryKey: driveKeys.drives(workspaceId), queryFn: () => api.drives(client, workspaceId), enabled })
}

export function useDriveMembers(driveId: string | undefined, enabled = true) {
  const { client, workspaceId } = useOrbit()
  return useQuery({ queryKey: driveKeys.members(workspaceId, driveId ?? ''), queryFn: () => api.driveMembers(client, workspaceId, driveId ?? ''), enabled: enabled && Boolean(driveId) })
}

export function useCreateDrive() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: (body: CreateDriveBody) => api.newDrive(client, workspaceId, body), onSettled: useInvalidateDrive() })
}

export function useUpdateDrive() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: ({ driveId, ...body }: UpdateDriveBody & { driveId: string }) => api.editDrive(client, workspaceId, driveId, body), onSettled: useInvalidateDrive() })
}

export function useTrashDrive() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: ({ driveId, version }: { driveId: string; version: number }) => api.removeDrive(client, workspaceId, driveId, version), onSettled: useInvalidateDrive() })
}

/** Add a member to a shared drive, or change their role. */
export function useSetMember() {
  const { client, workspaceId } = useOrbit()
  return useMutation({
    mutationFn: ({ driveId, userId, role }: { driveId: string; userId: string; role: DriveMemberRoleBody }) => api.putMember(client, workspaceId, driveId, userId, role),
    onSettled: useInvalidateDrive(),
  })
}

export function useRemoveMember() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: ({ driveId, userId }: { driveId: string; userId: string }) => api.dropMember(client, workspaceId, driveId, userId), onSettled: useInvalidateDrive() })
}

/** Delete everything in a drive's trash for good. */
export function useEmptyTrash() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: (driveId: string) => api.emptyTrash(client, workspaceId, driveId), onSettled: useInvalidateDrive() })
}

// ---- items

/** One folder (`parentId` null: the drive root), a page at a time. Pages are `{ items, next_cursor }`. */
export function useChildren(driveId: string | undefined, parentId: string | null, sort: DriveSort = DEFAULT_SORT, enabled = true) {
  const { client, workspaceId } = useOrbit()
  return useInfiniteQuery({
    queryKey: driveKeys.children(workspaceId, driveId ?? '', parentId, sort),
    queryFn: ({ pageParam }) => api.children(client, workspaceId, driveId ?? '', parentId, sort, pageParam || undefined),
    initialPageParam: '' as string,
    getNextPageParam: (last) => last.next_cursor ?? undefined,
    enabled: enabled && Boolean(driveId),
  })
}

/** An item with its breadcrumb path, the caller's role and whether they starred it. */
export function useItem(itemId: string | undefined) {
  const { client, workspaceId } = useOrbit()
  return useQuery({ queryKey: driveKeys.item(workspaceId, itemId ?? ''), queryFn: () => api.item(client, workspaceId, itemId ?? ''), enabled: Boolean(itemId), retry: false })
}

/** Search by name; runs once the query has text. */
export function useSearch(q: string, enabled = true) {
  const { client, workspaceId } = useOrbit()
  const text = q.trim()
  return useQuery({ queryKey: driveKeys.search(workspaceId, text), queryFn: () => api.search(client, workspaceId, text), enabled: enabled && text.length > 0 })
}

export function useRecent(enabled = true) {
  const { client, workspaceId } = useOrbit()
  return useQuery({ queryKey: driveKeys.recent(workspaceId), queryFn: () => api.recent(client, workspaceId), enabled })
}

export function useStarred(enabled = true) {
  const { client, workspaceId } = useOrbit()
  return useQuery({ queryKey: driveKeys.starred(workspaceId), queryFn: () => api.starred(client, workspaceId), enabled })
}

/** Items other members shared with the caller, a page at a time. */
export function useSharedWithMe(enabled = true) {
  const { client, workspaceId } = useOrbit()
  return useInfiniteQuery({
    queryKey: driveKeys.shared(workspaceId),
    queryFn: ({ pageParam }) => api.sharedWithMe(client, workspaceId, pageParam || undefined),
    initialPageParam: '' as string,
    getNextPageParam: (last) => last.next_cursor ?? undefined,
    enabled,
  })
}

/** The trashed items of one drive. */
export function useTrash(driveId: string | undefined, enabled = true) {
  const { client, workspaceId } = useOrbit()
  return useQuery({ queryKey: driveKeys.trash(workspaceId, driveId ?? ''), queryFn: () => api.trash(client, workspaceId, driveId ?? ''), enabled: enabled && Boolean(driveId) })
}

export function useCreateFolder() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: (body: DriveCreateFolderBody) => api.createFolder(client, workspaceId, body), onSettled: useInvalidateDrive() })
}

/** `version` is the item's version the user saw; a stale one answers 409 `conflict`. */
export function useRename() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: ({ itemId, name, version }: { itemId: string; name: string; version: number }) => api.rename(client, workspaceId, itemId, name, version), onSettled: useInvalidateDrive() })
}

export function useMove() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: (body: DriveMoveBody) => api.move(client, workspaceId, body), onSettled: useInvalidateDrive() })
}

export function useCopy() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: ({ itemId, ...body }: DriveCopyBody & { itemId: string }) => api.copy(client, workspaceId, itemId, body), onSettled: useInvalidateDrive() })
}

/** Star (`starred: true`) or unstar an item for the caller. */
export function useStar() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: ({ itemId, starred }: { itemId: string; starred: boolean }) => api.setStar(client, workspaceId, itemId, starred), onSettled: useInvalidateDrive() })
}

export function useTrashItems() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: (itemIds: string[]) => api.trashItems(client, workspaceId, itemIds), onSettled: useInvalidateDrive() })
}

export function useRestore() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: (itemId: string) => api.restore(client, workspaceId, itemId), onSettled: useInvalidateDrive() })
}

/** Delete a trashed item for good. */
export function useDeleteForever() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: (itemId: string) => api.deleteForever(client, workspaceId, itemId), onSettled: useInvalidateDrive() })
}

/** Tells the server the caller opened a file (it feeds Recent). A failure changes nothing for the viewer. */
export function useRecordView() {
  const { client, workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  // Recent can be the list under the viewer: it shows the file that was just opened.
  return (itemId: string) => api.recordView(client, workspaceId, itemId).then(() => queryClient.invalidateQueries({ queryKey: driveKeys.recent(workspaceId) }))
}

// ---- sharing

/** Who can open an item: its shares, the shares it inherits and the members of its drive. */
export function useAccess(itemId: string | undefined, enabled = true) {
  const { client, workspaceId } = useOrbit()
  return useQuery({ queryKey: driveKeys.access(workspaceId, itemId ?? ''), queryFn: () => api.access(client, workspaceId, itemId ?? ''), enabled: enabled && Boolean(itemId) })
}

/** Share an item with a member, or change their role. */
export function useSetShare() {
  const { client, workspaceId } = useOrbit()
  return useMutation({
    mutationFn: ({ itemId, userId, role }: { itemId: string; userId: string; role: DriveShareRoleBody }) => api.putShare(client, workspaceId, itemId, userId, role),
    onSettled: useInvalidateDrive(),
  })
}

export function useRemoveShare() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: ({ itemId, userId }: { itemId: string; userId: string }) => api.dropShare(client, workspaceId, itemId, userId), onSettled: useInvalidateDrive() })
}

/** Put a file Orbit already holds (an attachment, a page, chat or mail file) into a drive. */
export function useSaveToDrive() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: (body: DriveSaveBody) => api.saveFile(client, workspaceId, body), onSettled: useInvalidateDrive() })
}

// ---- admin

export function useAdminDrives(enabled = true) {
  const { client, workspaceId } = useOrbit()
  return useQuery({ queryKey: [...driveKeys.admin(workspaceId), 'drives'] as const, queryFn: () => api.adminDrives(client, workspaceId), enabled })
}

/** The personal drives of members who left. */
export function useOrphans(enabled = true) {
  const { client, workspaceId } = useOrbit()
  return useQuery({ queryKey: [...driveKeys.admin(workspaceId), 'orphans'] as const, queryFn: () => api.orphans(client, workspaceId), enabled })
}

export function useAdminUpdateDrive() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: ({ driveId, ...body }: UpdateDriveBody & { driveId: string }) => api.adminEditDrive(client, workspaceId, driveId, body), onSettled: useInvalidateDrive() })
}

export function useAdminSetMember() {
  const { client, workspaceId } = useOrbit()
  return useMutation({
    mutationFn: ({ driveId, userId, role }: { driveId: string; userId: string; role: DriveMemberRoleBody }) => api.adminPutMember(client, workspaceId, driveId, userId, role),
    onSettled: useInvalidateDrive(),
  })
}

export function useAdminRemoveMember() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: ({ driveId, userId }: { driveId: string; userId: string }) => api.adminDropMember(client, workspaceId, driveId, userId), onSettled: useInvalidateDrive() })
}

export function useDeleteOrphan() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: (driveId: string) => api.removeOrphan(client, workspaceId, driveId), onSettled: useInvalidateDrive() })
}

/** Move an orphaned personal drive into a shared drive or another member's My Drive. */
export function useTransferOrphan() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: ({ driveId, to }: { driveId: string; to: DriveTransferToBody }) => api.transferOrphan(client, workspaceId, driveId, to), onSettled: useInvalidateDrive() })
}

// ---- uploads

/**
 * The upload queue (`drive/uploadQueue.ts`) for the open workspace. The queue outlives screens, so an upload goes on
 * while the user browses; a stored file refetches the Drive lists.
 */
export function useDriveUploads() {
  const { client, session, workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  useEffect(() => {
    queue.deps.onChanged = (changed) => void queryClient.invalidateQueries({ queryKey: driveKeys.all(changed) })
  }, [queryClient])
  return {
    uploads: queue.useUploads(),
    enqueue: (target: queue.UploadTarget, picked: DrivePickedFile[]) => queue.enqueue({ session, client }, workspaceId, target, picked),
    cancel: queue.cancel,
    retry: queue.retry,
    clearFinished: queue.clearFinished,
  }
}
