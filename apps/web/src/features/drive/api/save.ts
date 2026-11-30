import { useMutation } from '@tanstack/react-query'
import { apiClient } from '@/api/client'
import { saveToDrive } from '@orbit/api/generated/sdk.gen'
import type { DriveSaveBody } from '@orbit/api/generated/types.gen'
import { required, useInvalidateDrive } from './shared'

/** Put a file Orbit already holds (an attachment, a page, chat or mail file) into a drive. */
export function useSaveToDrive(workspaceId: string) {
  const invalidate = useInvalidateDrive(workspaceId)
  return useMutation({
    mutationFn: async (body: DriveSaveBody) => {
      const { data } = await saveToDrive({ client: apiClient, path: { workspace_id: workspaceId }, body, throwOnError: true })
      return required(data, 'Save to Drive response was empty.')
    },
    onSettled: invalidate,
  })
}
