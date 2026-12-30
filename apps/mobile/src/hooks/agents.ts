/** The workspace's agents: their profiles and the writes, over `data/agents-api.ts`. */
import type { AgentBody, AgentRecord, MemberProfile } from '@orbit/api/generated/types.gen'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'

import type { UploadFile } from '../data/account-api'
import * as api from '../data/agents-api'
import { keys } from '../data/keys'
import { useOrbit } from '../orbit-context'

/** An agent's profile (title, bio); off without a `userId` (a new agent). */
export function useAgentProfile(userId: string | undefined) {
  const { client, workspaceId } = useOrbit()
  return useQuery({ queryKey: api.agentKeys.profile(workspaceId, userId ?? ''), queryFn: () => api.memberProfile(client, workspaceId, userId!), enabled: !!userId })
}

/** Create, update and set the picture of an agent; the members list and the agent's profile show the change. */
export function useAgentWrites() {
  const { client, workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  // A saved title and bio go into the cache first, so a failed refetch never leaves the old ones for the form to save
  // back. Returned so the mutation stays pending until the refetch ends.
  const changed = (userId: string, saved?: AgentRecord) => {
    if (saved) {
      queryClient.setQueryData<MemberProfile>(api.agentKeys.profile(workspaceId, userId), (old) => ({ ...old, user_id: userId, title: saved.title, bio: saved.bio }))
    }
    return Promise.all([
      queryClient.invalidateQueries({ queryKey: keys.members(workspaceId) }),
      queryClient.invalidateQueries({ queryKey: api.agentKeys.profile(workspaceId, userId) }),
    ])
  }
  return {
    create: useMutation({ mutationFn: (body: AgentBody) => api.addAgent(client, workspaceId, body), onSuccess: (agent) => changed(agent.user_id, agent) }),
    update: useMutation({ mutationFn: ({ userId, body }: { userId: string; body: AgentBody }) => api.saveAgent(client, workspaceId, userId, body), onSuccess: (agent) => changed(agent.user_id, agent) }),
    setAvatar: useMutation({
      mutationFn: ({ userId, file }: { userId: string; file: UploadFile | null }) => api.setAgentAvatar(client, workspaceId, userId, file),
      onSuccess: (_, { userId }) => changed(userId),
    }),
  }
}
