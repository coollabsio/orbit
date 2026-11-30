import { useMutation, useQuery } from '@tanstack/react-query'
import { apiClient } from '@/api/client'
import { getDriveItemAccess, removeDriveShare, setDriveShare } from '@orbit/api/generated/sdk.gen'
import type { DriveAccessList, DriveShareRoleBody } from '@orbit/api/generated/types.gen'
import { queryKeys } from '@/api/queryKeys'
import { required, useInvalidateDrive } from './shared'

/** Who can open an item: its shares, the shares it inherits and the members of its drive. */
export function useAccess(workspaceId: string, itemId: string | undefined, enabled = true) {
  return useQuery({
    queryKey: queryKeys.drive.access(workspaceId, itemId ?? ''),
    queryFn: async (): Promise<DriveAccessList> => {
      const { data } = await getDriveItemAccess({ client: apiClient, path: { workspace_id: workspaceId, item_id: itemId ?? '' }, throwOnError: true })
      return required(data, 'Access response was empty.')
    },
    enabled: enabled && Boolean(itemId),
  })
}

/** Share an item with a member, or change their role. */
export function useSetShare(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async ({ itemId, userId, role }: { itemId: string; userId: string; role: DriveShareRoleBody }) => {
      await setDriveShare({ client: apiClient, path: { workspace_id: workspaceId, item_id: itemId, user_id: userId }, body: { role }, throwOnError: true })
    },
    onSettled: invalidate,
  })
}

export function useRemoveShare(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async ({ itemId, userId }: { itemId: string; userId: string }) => {
      await removeDriveShare({ client: apiClient, path: { workspace_id: workspaceId, item_id: itemId, user_id: userId }, throwOnError: true })
    },
    onSettled: invalidate,
  })
}
