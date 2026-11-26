import { useMutation, useQuery } from '@tanstack/react-query'
import { apiClient } from '@/api/client'
import {
  adminRemoveDriveMember,
  adminSetDriveMember,
  adminUpdateDrive,
  deleteDriveOrphan,
  listDriveAdminDrives,
  listDriveOrphans,
  transferDriveOrphan,
} from '@orbit/api/generated/sdk.gen'
import type { AdminDriveList, DriveMemberRoleBody, DriveOrphanList, DriveTransferToBody, UpdateDriveBody } from '@orbit/api/generated/types.gen'
import { queryKeys } from '@/api/queryKeys'
import { required, useInvalidateDrive } from './shared'

/** Every shared drive of the workspace, for its admins. */
export function useAdminDrives(workspaceId: string, enabled = true) {
  return useQuery({
    queryKey: [...queryKeys.drive.admin(workspaceId), 'drives'] as const,
    queryFn: async (): Promise<AdminDriveList> => {
      const { data } = await listDriveAdminDrives({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })
      return required(data, 'Admin drives response was empty.')
    },
    enabled,
  })
}

/** The personal drives of members who left. */
export function useOrphans(workspaceId: string, enabled = true) {
  return useQuery({
    queryKey: [...queryKeys.drive.admin(workspaceId), 'orphans'] as const,
    queryFn: async (): Promise<DriveOrphanList> => {
      const { data } = await listDriveOrphans({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })
      return required(data, 'Orphans response was empty.')
    },
    enabled,
  })
}

export function useAdminUpdateDrive(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async ({ driveId, ...body }: UpdateDriveBody & { driveId: string }) => {
      const { data } = await adminUpdateDrive({ client: apiClient, path: { workspace_id: workspaceId, drive_id: driveId }, body, throwOnError: true })
      return required(data, 'Update drive response was empty.')
    },
    onSettled: invalidate,
  })
}

export function useAdminSetMember(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async ({ driveId, userId, role }: { driveId: string; userId: string; role: DriveMemberRoleBody }) => {
      await adminSetDriveMember({ client: apiClient, path: { workspace_id: workspaceId, drive_id: driveId, user_id: userId }, body: { role }, throwOnError: true })
    },
    onSettled: invalidate,
  })
}

export function useAdminRemoveMember(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async ({ driveId, userId }: { driveId: string; userId: string }) => {
      await adminRemoveDriveMember({ client: apiClient, path: { workspace_id: workspaceId, drive_id: driveId, user_id: userId }, throwOnError: true })
    },
    onSettled: invalidate,
  })
}

export function useDeleteOrphan(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async (driveId: string) => {
      await deleteDriveOrphan({ client: apiClient, path: { workspace_id: workspaceId, drive_id: driveId }, throwOnError: true })
    },
    onSettled: invalidate,
  })
}

/** Move an orphaned personal drive into a shared drive or another member's My Drive. */
export function useTransferOrphan(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async ({ driveId, to }: { driveId: string; to: DriveTransferToBody }) => {
      await transferDriveOrphan({ client: apiClient, path: { workspace_id: workspaceId, drive_id: driveId }, body: { to }, throwOnError: true })
    },
    onSettled: invalidate,
  })
}
