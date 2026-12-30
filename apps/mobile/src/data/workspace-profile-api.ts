/** The caller's separate profile for one workspace (#49; the web's Account → Profile card) over the generated SDK. No React. */
import { deleteWorkspaceProfile, getWorkspaceProfile, putWorkspaceProfile } from '@orbit/api/generated/sdk.gen'
import type { WorkspaceProfile, WorkspaceProfileBody } from '@orbit/api/generated/types.gen'

import type { OrbitClient } from './orbit'

export type { WorkspaceProfile }

export const workspaceProfileKey = (workspaceId: string) => ['workspace-profile', workspaceId] as const

export async function workspaceProfile(client: OrbitClient, workspaceId: string): Promise<WorkspaceProfile> {
  return (await getWorkspaceProfile({ client, path: { workspace_id: workspaceId }, throwOnError: true })).data
}

/** Turns on or replaces (a body) or turns off (`null`) the separate profile. */
export async function setWorkspaceProfile(client: OrbitClient, workspaceId: string, body: WorkspaceProfileBody | null): Promise<WorkspaceProfile> {
  const path = { workspace_id: workspaceId }
  if (!body) {
    await deleteWorkspaceProfile({ client, path, throwOnError: true })
    return { enabled: false }
  }
  return (await putWorkspaceProfile({ client, path, body, throwOnError: true })).data
}
