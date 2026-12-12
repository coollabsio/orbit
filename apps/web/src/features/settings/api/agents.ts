import { useMutation, useQueryClient } from '@tanstack/react-query'
import { apiClient } from '@/api/client'
import { queryKeys } from '@/api/queryKeys'
import { createAgent, removeAgentAvatar, updateAgent, uploadAgentAvatar } from '@orbit/api/generated/sdk.gen'
import type { AgentBody } from '@orbit/api/generated/types.gen'

/** The members list and the agent's profile (title, bio) show what these change. */
function useInvalidateAgent(workspaceId: string) {
  const queryClient = useQueryClient()
  return (userId?: string) => {
    void queryClient.invalidateQueries({ queryKey: queryKeys.members(workspaceId) })
    if (userId) void queryClient.invalidateQueries({ queryKey: queryKeys.memberProfile(workspaceId, userId) })
  }
}

export function useCreateAgent(workspaceId: string) {
  const invalidate = useInvalidateAgent(workspaceId)
  return useMutation({
    mutationFn: async (body: AgentBody) => {
      const { data } = await createAgent({ client: apiClient, path: { workspace_id: workspaceId }, body, throwOnError: true })
      if (!data) throw new Error('Agent response was empty.')
      return data
    },
    onSuccess: (agent) => invalidate(agent.user_id),
  })
}

export function useUpdateAgent(workspaceId: string) {
  const invalidate = useInvalidateAgent(workspaceId)
  return useMutation({
    mutationFn: async ({ userId, body }: { userId: string; body: AgentBody }) => {
      const { data } = await updateAgent({ client: apiClient, path: { workspace_id: workspaceId, user_id: userId }, body, throwOnError: true })
      if (!data) throw new Error('Agent response was empty.')
      return data
    },
    onSuccess: (agent) => invalidate(agent.user_id),
  })
}

/** Upload (a 256 px square from `avatarImage`) or remove (`null`) an agent's profile picture. */
export function useSetAgentAvatar(workspaceId: string) {
  const invalidate = useInvalidateAgent(workspaceId)
  return useMutation({
    mutationFn: async ({ userId, image }: { userId: string; image: Blob | null }) => {
      const path = { workspace_id: workspaceId, user_id: userId }
      if (image) await uploadAgentAvatar({ client: apiClient, path, body: { file: image }, throwOnError: true })
      else await removeAgentAvatar({ client: apiClient, path, throwOnError: true })
    },
    onSuccess: (_, { userId }) => invalidate(userId),
  })
}
