import type { DriveAccessList, DriveMemberRoleBody, DriveSaveSource, DriveShareRoleBody } from '@orbit/api/generated/types.gen'
import { ApiProblem } from '@orbit/api/problem'
import { storedFile } from '@orbit/editor/storedFile'

export const ROLE_LABEL: Record<string, string> = { owner: 'Owner', manager: 'Manager', editor: 'Editor', commenter: 'Commenter', viewer: 'Viewer' }

export const roleLabel = (role: string) => ROLE_LABEL[role] ?? role

const ITEM_ROLES: DriveShareRoleBody[] = ['viewer', 'commenter', 'editor']
const MEMBER_ROLES: DriveMemberRoleBody[] = ['viewer', 'commenter', 'editor', 'manager']

/**
 * The roles the caller may give when sharing an item. An item is never shared as manager, so an editor gives at most
 * editor, as the server enforces; a viewer or commenter cannot share at all.
 */
export function shareRoleOptions(ownRole: string | null | undefined): DriveShareRoleBody[] {
  return ownRole === 'owner' || ownRole === 'manager' || ownRole === 'editor' ? ITEM_ROLES : []
}

/** The roles a drive's member can be given: only a manager picks them, and only a manager can give `manager`. */
export function memberRoleOptions(driveRole: string | null | undefined): DriveMemberRoleBody[] {
  return driveRole === 'manager' ? MEMBER_ROLES : []
}

export interface AccessGroup {
  key: string
  label: string
  /** Only the direct shares can be changed or removed here. */
  direct: boolean
  rows: { userId: string; role: string }[]
}

/**
 * The "Who has access" list: shared directly, from each folder above (named by `folderName`), the drive's members
 * and the linked project. Empty groups are left out.
 */
export function accessGroups(access: DriveAccessList, folderName: (folderId: string) => string): AccessGroup[] {
  const groups: AccessGroup[] = [{ key: 'direct', label: 'Shared directly', direct: true, rows: access.shares.map((share) => ({ userId: share.user_id, role: share.role })) }]
  const folders = new Map<string, AccessGroup>()
  for (const share of access.inherited) {
    let group = folders.get(share.from_item_id)
    if (!group) {
      group = { key: `folder:${share.from_item_id}`, label: `From folder “${folderName(share.from_item_id)}”`, direct: false, rows: [] }
      folders.set(share.from_item_id, group)
    }
    group.rows.push({ userId: share.user_id, role: share.role })
  }
  groups.push(...folders.values())
  groups.push({ key: 'drive', label: 'Drive members', direct: false, rows: access.drive_members.map((member) => ({ userId: member.user_id, role: member.role })) })
  if (access.project) groups.push({ key: 'project', label: `Project “${access.project.name}”`, direct: false, rows: [] })
  return groups.filter((group) => group.rows.length > 0 || group.key === 'project')
}

/** A short reason for a failed share or member change. */
export function driveErrorMessage(error: unknown, fallback: string): string {
  if (error instanceof ApiProblem) {
    if (error.code === 'last_manager') return 'A shared drive needs at least one manager. Make someone else a manager first.'
    if (error.code === 'conflict') return 'The drive changed while you were editing. It was reloaded: check it and try again.'
    if (error.code === 'share_guest') return 'Guests cannot open Drive files.'
    if (error.code === 'share_with_self') return 'You already have access.'
    if (error.code === 'item_trashed') return 'Restore the item from the trash first.'
    if (error.code === 'project_has_drive') return 'That project is already linked to another shared drive.'
    if (error.status === 403) return 'You do not have permission to do that.'
    if (error.detail) return error.detail
  }
  return fallback
}

/** What to tell the user when "Save to Drive" fails. */
export function saveErrorMessage(error: unknown): string {
  if (error instanceof ApiProblem) {
    if (error.code === 'storage_quota_exceeded') return 'Not enough storage'
    if (error.code === 'drive_file_too_large' || error.status === 413) return 'This file is larger than the Drive limit'
    if (error.status === 403 || error.status === 404) return "You can't save this file"
    if (error.code === 'name_taken' || error.code === 'too_deep' || error.code === 'item_trashed') return error.detail || 'The file was not saved.'
  }
  return 'The file was not saved.'
}

export type PickPerson = { id: string; name: string }

/**
 * Who can be added to a share, a drive or a transfer: workspace members who are not guests (a guest has no Drive),
 * not suspended, not `userId` (the caller or the former member) and not in `excludeIds`. By name.
 */
export function drivePeople(
  members: readonly { user_id: string; display_name: string; role: string; suspended_at?: string | null }[],
  userId: string | null,
  excludeIds: readonly string[] = [],
): PickPerson[] {
  return members
    .filter((member) => member.role !== 'guest' && !member.suspended_at && member.user_id !== userId && !excludeIds.includes(member.user_id))
    .map((member) => ({ id: member.user_id, name: member.display_name }))
    .sort((a, b) => a.name.localeCompare(b.name))
}

/** The projects another shared drive holds: a project links to at most one drive, so these cannot be picked. */
export function heldProjectIds(drives: readonly { id: string; project_id: string | null }[], driveId: string): Set<string> {
  return new Set(drives.flatMap((other) => (other.id !== driveId && other.project_id ? [other.project_id] : [])))
}

/** The drives "Save to Drive" may write into: the caller's own, and the shared ones where they manage or edit. */
export function saveTargets<T extends { kind: string; role: string | null }>(drives: readonly T[]): T[] {
  return drives.filter((drive) => drive.kind === 'personal' || drive.role === 'manager' || drive.role === 'editor')
}

export const driveDisplayName = (drive: { kind: string; name: string | null }) => (drive.kind === 'personal' ? 'My Drive' : (drive.name ?? 'Shared drive'))

type SaveSource = DriveSaveSource

/** The `source` of `POST /drive/save` for each place a file can come from (the web's `saveSource` callbacks). */
export const taskAttachmentSource = (id: string): SaveSource => ({ kind: 'task_attachment', id })
/** A file inside task text (`splitInlineFiles`), from its download path. */
export function inlineFileSource(path: string): SaveSource | undefined {
  const file = storedFile(path)
  return file ? { kind: file.kind, id: file.id } : undefined
}
export const chatFileSource = (id: string): SaveSource => ({ kind: 'chat_file', id })
export const mailFileSource = (id: string): SaveSource => ({ kind: 'mail_file', id })
export const mailPartSource = (messageId: string, partId: string): SaveSource => ({ kind: 'mail_part', id: messageId, part_id: partId })

/** The body of `POST /drive/save`: the target drive and folder (`null`: the drive root) and where the file comes from. */
export const saveBody = (driveId: string, parentId: string | null, source: SaveSource) => ({ drive_id: driveId, parent_id: parentId, source })
