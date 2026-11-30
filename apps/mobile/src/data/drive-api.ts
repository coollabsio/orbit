/**
 * The Drive calls over the generated SDK, as plain functions (no React, no React Native), the mirror of the web's
 * `features/drive/api`. The hooks are in `hooks/drive.ts`.
 */
import {
  adminRemoveDriveMember,
  adminSetDriveMember,
  adminUpdateDrive,
  copyDriveItem,
  createDrive,
  createDriveFolder,
  deleteDriveItem,
  deleteDriveOrphan,
  emptyDriveTrash,
  getDriveItem,
  getDriveItemAccess,
  listDriveAdminDrives,
  listDriveItems,
  listDriveMembers,
  listDriveOrphans,
  listDriveRecent,
  listDrives,
  listDriveSharedWithMe,
  listDriveStarred,
  listDriveTrash,
  moveDriveItems,
  removeDriveMember,
  removeDriveShare,
  renameDriveItem,
  restoreDriveItem,
  saveToDrive,
  searchDrive,
  setDriveMember,
  setDriveShare,
  starDriveItem,
  transferDriveOrphan,
  trashDrive,
  trashDriveItems,
  unstarDriveItem,
  updateDrive,
  viewDriveItem,
} from '@orbit/api/generated/sdk.gen'
import type {
  AdminDriveList,
  CreateDriveBody,
  Drive,
  DriveAccessList,
  DriveCopyBody,
  DriveCreateFolderBody,
  DriveHitPage,
  DriveItem,
  DriveItemList,
  DriveItemPage,
  DriveItemView,
  DriveMember,
  DriveMemberRoleBody,
  DriveMoveBody,
  DriveOrphanList,
  DriveSaveBody,
  DriveShareRoleBody,
  DriveTransferToBody,
  UpdateDriveBody,
} from '@orbit/api/generated/types.gen'

import type { OrbitClient } from './orbit'

export type DriveSortKey = 'name' | 'modified' | 'size'
export type DriveSort = { sort: DriveSortKey; desc: boolean }

/** Folders come first; the default listing is by name. */
export const DEFAULT_SORT: DriveSort = { sort: 'name', desc: false }
export const PAGE_SIZE = 100

/**
 * Under the `drive` prefix, which the workspace events socket refreshes (`workspaceDataKeys`), so a change another
 * member makes reaches every list.
 */
export const driveKeys = {
  all: (workspaceId: string) => ['drive', workspaceId] as const,
  drives: (workspaceId: string) => ['drive', workspaceId, 'drives'] as const,
  members: (workspaceId: string, driveId: string) => ['drive', workspaceId, 'members', driveId] as const,
  children: (workspaceId: string, driveId: string, parentId: string | null, sort: DriveSort) => ['drive', workspaceId, 'children', driveId, parentId, sort] as const,
  item: (workspaceId: string, itemId: string) => ['drive', workspaceId, 'item', itemId] as const,
  search: (workspaceId: string, q: string) => ['drive', workspaceId, 'search', q] as const,
  recent: (workspaceId: string) => ['drive', workspaceId, 'recent'] as const,
  starred: (workspaceId: string) => ['drive', workspaceId, 'starred'] as const,
  shared: (workspaceId: string) => ['drive', workspaceId, 'shared'] as const,
  trash: (workspaceId: string, driveId: string) => ['drive', workspaceId, 'trash', driveId] as const,
  access: (workspaceId: string, itemId: string) => ['drive', workspaceId, 'access', itemId] as const,
  admin: (workspaceId: string) => ['drive', workspaceId, 'admin'] as const,
}

const ws = (workspaceId: string) => ({ workspace_id: workspaceId })
const drivePath = (workspaceId: string, driveId: string) => ({ workspace_id: workspaceId, drive_id: driveId })
const itemPath = (workspaceId: string, itemId: string) => ({ workspace_id: workspaceId, item_id: itemId })

// ---- drives

/** The drives the caller can open: My Drive first, then the shared drives. */
export async function drives(client: OrbitClient, workspaceId: string): Promise<Drive[]> {
  return (await listDrives({ client, path: ws(workspaceId), throwOnError: true })).data.items
}

export async function driveMembers(client: OrbitClient, workspaceId: string, driveId: string): Promise<DriveMember[]> {
  return (await listDriveMembers({ client, path: drivePath(workspaceId, driveId), throwOnError: true })).data.items
}

export async function newDrive(client: OrbitClient, workspaceId: string, body: CreateDriveBody): Promise<Drive> {
  return (await createDrive({ client, path: ws(workspaceId), body, throwOnError: true })).data
}

export async function editDrive(client: OrbitClient, workspaceId: string, driveId: string, body: UpdateDriveBody): Promise<Drive> {
  return (await updateDrive({ client, path: drivePath(workspaceId, driveId), body, throwOnError: true })).data
}

export async function removeDrive(client: OrbitClient, workspaceId: string, driveId: string, version: number): Promise<void> {
  await trashDrive({ client, path: drivePath(workspaceId, driveId), query: { expected_version: version }, throwOnError: true })
}

export async function putMember(client: OrbitClient, workspaceId: string, driveId: string, userId: string, role: DriveMemberRoleBody): Promise<void> {
  await setDriveMember({ client, path: { ...drivePath(workspaceId, driveId), user_id: userId }, body: { role }, throwOnError: true })
}

export async function dropMember(client: OrbitClient, workspaceId: string, driveId: string, userId: string): Promise<void> {
  await removeDriveMember({ client, path: { ...drivePath(workspaceId, driveId), user_id: userId }, throwOnError: true })
}

/** Delete everything in a drive's trash for good. */
export async function emptyTrash(client: OrbitClient, workspaceId: string, driveId: string): Promise<void> {
  await emptyDriveTrash({ client, path: drivePath(workspaceId, driveId), throwOnError: true })
}

// ---- items

/** One page of a folder (`parentId` null: the drive root). `cursor` is the previous page's `next_cursor`. */
export async function children(client: OrbitClient, workspaceId: string, driveId: string, parentId: string | null, sort: DriveSort, cursor?: string): Promise<DriveItemPage> {
  return (
    await listDriveItems({
      client,
      path: drivePath(workspaceId, driveId),
      query: { ...(parentId ? { parent_id: parentId } : {}), ...(cursor ? { cursor } : {}), sort: sort.sort, desc: sort.desc, limit: PAGE_SIZE },
      throwOnError: true,
    })
  ).data
}

/** An item with its breadcrumb path, the caller's role and whether they starred it. */
export async function item(client: OrbitClient, workspaceId: string, itemId: string): Promise<DriveItemView> {
  return (await getDriveItem({ client, path: itemPath(workspaceId, itemId), throwOnError: true })).data
}

export async function search(client: OrbitClient, workspaceId: string, q: string): Promise<DriveHitPage> {
  return (await searchDrive({ client, path: ws(workspaceId), query: { q }, throwOnError: true })).data
}

export async function recent(client: OrbitClient, workspaceId: string): Promise<DriveHitPage> {
  return (await listDriveRecent({ client, path: ws(workspaceId), throwOnError: true })).data
}

export async function starred(client: OrbitClient, workspaceId: string): Promise<DriveHitPage> {
  return (await listDriveStarred({ client, path: ws(workspaceId), throwOnError: true })).data
}

/** Items other members shared with the caller, a page at a time. */
export async function sharedWithMe(client: OrbitClient, workspaceId: string, cursor?: string): Promise<DriveItemPage> {
  return (await listDriveSharedWithMe({ client, path: ws(workspaceId), query: { ...(cursor ? { cursor } : {}), limit: PAGE_SIZE }, throwOnError: true })).data
}

export async function trash(client: OrbitClient, workspaceId: string, driveId: string): Promise<DriveItemList> {
  return (await listDriveTrash({ client, path: drivePath(workspaceId, driveId), throwOnError: true })).data
}

export async function createFolder(client: OrbitClient, workspaceId: string, body: DriveCreateFolderBody): Promise<DriveItem> {
  return (await createDriveFolder({ client, path: ws(workspaceId), body, throwOnError: true })).data
}

/** `version` is the item's version the user saw; a stale one answers 409 `conflict`. */
export async function rename(client: OrbitClient, workspaceId: string, itemId: string, name: string, version: number): Promise<DriveItem> {
  return (await renameDriveItem({ client, path: itemPath(workspaceId, itemId), body: { name, expected_version: version }, throwOnError: true })).data
}

export async function move(client: OrbitClient, workspaceId: string, body: DriveMoveBody): Promise<DriveItemList> {
  return (await moveDriveItems({ client, path: ws(workspaceId), body, throwOnError: true })).data
}

export async function copy(client: OrbitClient, workspaceId: string, itemId: string, body: DriveCopyBody): Promise<DriveItem> {
  return (await copyDriveItem({ client, path: itemPath(workspaceId, itemId), body, throwOnError: true })).data
}

export async function setStar(client: OrbitClient, workspaceId: string, itemId: string, on: boolean): Promise<void> {
  const request = { client, path: itemPath(workspaceId, itemId), throwOnError: true as const }
  if (on) await starDriveItem(request)
  else await unstarDriveItem(request)
}

export async function trashItems(client: OrbitClient, workspaceId: string, itemIds: string[]): Promise<DriveItemList> {
  return (await trashDriveItems({ client, path: ws(workspaceId), body: { item_ids: itemIds }, throwOnError: true })).data
}

export async function restore(client: OrbitClient, workspaceId: string, itemId: string): Promise<DriveItem> {
  return (await restoreDriveItem({ client, path: itemPath(workspaceId, itemId), throwOnError: true })).data
}

/** Delete a trashed item for good. */
export async function deleteForever(client: OrbitClient, workspaceId: string, itemId: string): Promise<void> {
  await deleteDriveItem({ client, path: itemPath(workspaceId, itemId), throwOnError: true })
}

/** Tells the server the caller opened a file (it feeds Recent). A failure changes nothing for the viewer. */
export function recordView(client: OrbitClient, workspaceId: string, itemId: string): Promise<unknown> {
  return viewDriveItem({ client, path: itemPath(workspaceId, itemId) }).catch(() => undefined)
}

/** The status of an uploaded item: `processing` until the server stored the bytes. */
export async function itemStatus(client: OrbitClient, workspaceId: string, itemId: string): Promise<DriveItem['status']> {
  return (await item(client, workspaceId, itemId)).item.status
}

// ---- sharing

/** Who can open an item: its shares, the shares it inherits and the members of its drive. */
export async function access(client: OrbitClient, workspaceId: string, itemId: string): Promise<DriveAccessList> {
  return (await getDriveItemAccess({ client, path: itemPath(workspaceId, itemId), throwOnError: true })).data
}

export async function putShare(client: OrbitClient, workspaceId: string, itemId: string, userId: string, role: DriveShareRoleBody): Promise<void> {
  await setDriveShare({ client, path: { ...itemPath(workspaceId, itemId), user_id: userId }, body: { role }, throwOnError: true })
}

export async function dropShare(client: OrbitClient, workspaceId: string, itemId: string, userId: string): Promise<void> {
  await removeDriveShare({ client, path: { ...itemPath(workspaceId, itemId), user_id: userId }, throwOnError: true })
}

/** Put a file Orbit already holds (an attachment, a page, chat or mail file) into a drive. */
export async function saveFile(client: OrbitClient, workspaceId: string, body: DriveSaveBody) {
  return (await saveToDrive({ client, path: ws(workspaceId), body, throwOnError: true })).data
}

// ---- admin

export async function adminDrives(client: OrbitClient, workspaceId: string): Promise<AdminDriveList> {
  return (await listDriveAdminDrives({ client, path: ws(workspaceId), throwOnError: true })).data
}

export async function orphans(client: OrbitClient, workspaceId: string): Promise<DriveOrphanList> {
  return (await listDriveOrphans({ client, path: ws(workspaceId), throwOnError: true })).data
}

export async function adminEditDrive(client: OrbitClient, workspaceId: string, driveId: string, body: UpdateDriveBody): Promise<Drive> {
  return (await adminUpdateDrive({ client, path: drivePath(workspaceId, driveId), body, throwOnError: true })).data
}

export async function adminPutMember(client: OrbitClient, workspaceId: string, driveId: string, userId: string, role: DriveMemberRoleBody): Promise<void> {
  await adminSetDriveMember({ client, path: { ...drivePath(workspaceId, driveId), user_id: userId }, body: { role }, throwOnError: true })
}

export async function adminDropMember(client: OrbitClient, workspaceId: string, driveId: string, userId: string): Promise<void> {
  await adminRemoveDriveMember({ client, path: { ...drivePath(workspaceId, driveId), user_id: userId }, throwOnError: true })
}

export async function removeOrphan(client: OrbitClient, workspaceId: string, driveId: string): Promise<void> {
  await deleteDriveOrphan({ client, path: drivePath(workspaceId, driveId), throwOnError: true })
}

/** Move an orphaned personal drive into a shared drive or another member's My Drive. */
export async function transferOrphan(client: OrbitClient, workspaceId: string, driveId: string, to: DriveTransferToBody): Promise<void> {
  await transferDriveOrphan({ client, path: drivePath(workspaceId, driveId), body: { to }, throwOnError: true })
}
