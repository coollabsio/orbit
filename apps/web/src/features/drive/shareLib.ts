import type { DriveAccessList, DriveMemberRoleBody, DriveShareRoleBody } from '@orbit/api/generated/types.gen'
import { ApiProblem } from '@orbit/api/problem'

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
    if (error.code === 'storage_quota_exceeded' || error.status === 507) return 'Not enough storage'
    if (error.code === 'drive_file_too_large' || error.status === 413) return 'This file is larger than the Drive limit'
    if (error.status === 403 || error.status === 404) return "You can't save this file"
    if (error.code === 'name_taken' || error.code === 'too_deep' || error.code === 'item_trashed') return error.detail || 'The file was not saved.'
  }
  return 'The file was not saved.'
}
