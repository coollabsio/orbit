import { useMutation, useQuery } from '@tanstack/react-query'
import { apiClient } from '@/api/client'
import { createDrive, listDrives, setDriveMember, removeDriveMember, updateDrive, trashDrive, emptyDriveTrash } from '@orbit/api/generated/sdk.gen'
import type { CreateDriveBody, Drive, DriveMemberRoleBody, UpdateDriveBody } from '@orbit/api/generated/types.gen'
import { queryKeys } from '@/api/queryKeys'
import { required, useInvalidateDrive } from './shared'

/** The drives the caller can open: My Drive first, then the shared drives. */
export function useDrives(workspaceId: string, enabled = true) {
  return useQuery({
    queryKey: queryKeys.drive.drives(workspaceId),
    queryFn: async (): Promise<Drive[]> => {
      const { data } = await listDrives({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })
      return required(data, 'Drives response was empty.').items
    },
    enabled,
  })
}

export function useCreateDrive(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async (body: CreateDriveBody) => {
      const { data } = await createDrive({ client: apiClient, path: { workspace_id: workspaceId }, body, throwOnError: true })
      return required(data, 'Create drive response was empty.')
    },
    onSettled: invalidate,
  })
}

export function useUpdateDrive(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async ({ driveId, ...body }: UpdateDriveBody & { driveId: string }) => {
      const { data } = await updateDrive({ client: apiClient, path: { workspace_id: workspaceId, drive_id: driveId }, body, throwOnError: true })
      return required(data, 'Update drive response was empty.')
    },
    onSettled: invalidate,
  })
}

export function useTrashDrive(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async (driveId: string) => {
      await trashDrive({ client: apiClient, path: { workspace_id: workspaceId, drive_id: driveId }, throwOnError: true })
    },
    onSettled: invalidate,
  })
}

/** Add a member to a shared drive, or change their role. */
export function useSetMember(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async ({ driveId, userId, role }: { driveId: string; userId: string; role: DriveMemberRoleBody }) => {
      await setDriveMember({ client: apiClient, path: { workspace_id: workspaceId, drive_id: driveId, user_id: userId }, body: { role }, throwOnError: true })
    },
    onSettled: invalidate,
  })
}

export function useRemoveMember(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async ({ driveId, userId }: { driveId: string; userId: string }) => {
      await removeDriveMember({ client: apiClient, path: { workspace_id: workspaceId, drive_id: driveId, user_id: userId }, throwOnError: true })
    },
    onSettled: invalidate,
  })
}

/** Delete everything in a drive's trash for good. */
export function useEmptyTrash(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async (driveId: string) => {
      await emptyDriveTrash({ client: apiClient, path: { workspace_id: workspaceId, drive_id: driveId }, throwOnError: true })
    },
    onSettled: invalidate,
  })
}
