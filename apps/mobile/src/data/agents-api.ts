/** The workspace's agents (the web's Agents page): AI companions that work as members and act through API tokens. No React. */
import { createAgent, getMemberProfile, removeAgentAvatar, updateAgent, uploadAgentAvatar } from '@orbit/api/generated/sdk.gen'
import type { AgentBody, AgentRecord, MemberProfile } from '@orbit/api/generated/types.gen'

import { multipart, type UploadFile } from './account-api'
import type { OrbitClient } from './orbit'

export const agentKeys = {
  profile: (workspaceId: string, userId: string) => ['member-profile', workspaceId, userId] as const,
}

/** The name, title and bio the server takes: trimmed, an empty title or bio sent as none. */
export function agentBody(form: { name: string; title: string; bio: string }): AgentBody {
  return { display_name: form.name.trim(), title: form.title.trim() || null, bio: form.bio.trim() || null }
}

export async function addAgent(client: OrbitClient, workspaceId: string, body: AgentBody): Promise<AgentRecord> {
  return (await createAgent({ client, path: { workspace_id: workspaceId }, body, throwOnError: true })).data
}

export async function saveAgent(client: OrbitClient, workspaceId: string, userId: string, body: AgentBody): Promise<AgentRecord> {
  return (await updateAgent({ client, path: { workspace_id: workspaceId, user_id: userId }, body, throwOnError: true })).data
}

/** Uploads (an image) or removes (`null`) an agent's profile picture. */
export async function setAgentAvatar(client: OrbitClient, workspaceId: string, userId: string, file: UploadFile | null): Promise<void> {
  const path = { workspace_id: workspaceId, user_id: userId }
  if (file) await uploadAgentAvatar({ client, path, body: { file: file as Blob }, bodySerializer: multipart(file), throwOnError: true })
  else await removeAgentAvatar({ client, path, throwOnError: true })
}

/** A member's profile, where an agent's title and bio are. */
export async function memberProfile(client: OrbitClient, workspaceId: string, userId: string): Promise<MemberProfile> {
  return (await getMemberProfile({ client, path: { workspace_id: workspaceId, user_id: userId }, throwOnError: true })).data
}
