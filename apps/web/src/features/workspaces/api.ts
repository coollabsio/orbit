import { keepPreviousData, type QueryClient, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { apiClient, type createApiClient } from '@/api/client'
import { fetchAllPages } from '@/api/pagination'
import { queryKeys } from '@/api/queryKeys'
import { connectionRetryDelay, retryConnectionFailure } from '@/lib/connection'
import {
  acceptInvitation,
  previewInvitation,
  changeMemberRole,
  createInvitation,
  createRole,
  deleteRole,
  createWorkspace,
  deleteStorageFile,
  deleteWorkspace,
  getWorkspaceBucket,
  getWorkspaceStorage,
  removeWorkspaceBucket,
  saveWorkspaceBucket,
  listInvitations,
  listMembers,
  listProjectGrants,
  listRoles,
  listWorkspaces,
  removeMember,
  renameWorkspace,
  revokeInvitation,
  revokeProjectGrant,
  setMemberCustomRole,
  setProjectGrant,
  setTaskProperties,
  transferOwnership,
  updateRole,
} from '@orbit/api/generated/sdk.gen'
import { STORAGE_FILES_PAGE } from '@orbit/api/storage'
import type { AcceptBody, OptionalTaskProperty, InvitationBody, MemberRecord, ProjectGrantBody, RoleBody, RoleCreateBody, RoleUpdateBody, S3Body, WorkspaceBucketView, WorkspaceRecord } from '@orbit/api/generated/types.gen'
import type { User } from './models'

type ApiClient = ReturnType<typeof createApiClient>

function required<T>(data: T | undefined, message: string): T {
  if (data === undefined) throw new Error(message)
  return data
}

export function workspacesQueryOptions(client: ApiClient = apiClient) {
  return {
    queryKey: queryKeys.workspaces,
    queryFn: async () => {
      const { data } = await listWorkspaces({ client, throwOnError: true })
      return required(data, 'Workspaces response was empty.')
    },
  }
}

const ROLE_LABELS = { owner: 'Owner', admin: 'Admin', member: 'Member', guest: 'Guest' } as const

/** A stable color per user, for the initials of people without a profile picture. */
export function userColor(userId: string) {
  const hue = [...userId].reduce((total, character) => total + character.charCodeAt(0), 0) % 360
  return `hsl(${hue} 55% 48%)`
}

export function memberFromRecord(member: MemberRecord): User {
  return {
    id: member.user_id,
    membershipId: member.id,
    name: member.display_name,
    // a guest gets no address of the others: their handle is their name then
    handle: member.email.split('@')[0] || member.display_name,
    email: member.email,
    role: ROLE_LABELS[member.role],
    color: userColor(member.user_id),
    avatarUrl: member.avatar_url ?? null,
    title: '',
    roleIds: [],
    version: member.version,
    can: { changeRole: member.can_change_role, remove: member.can_remove, transferOwnership: member.can_transfer_ownership },
    suspended: Boolean(member.suspended_at),
    customRole: member.custom_role ?? null,
    agent: member.agent,
  }
}

export function useWorkspaces() {
  // A core query: a network or 5xx failure retries with backoff.
  return useQuery({ ...workspacesQueryOptions(), retry: retryConnectionFailure, retryDelay: connectionRetryDelay })
}

export function useMembers(workspaceId: string | null) {
  return useQuery(membersQueryOptions(workspaceId))
}

const withoutGuests = (members: User[]) => members.filter((member) => member.role !== 'Guest')

/** The members without guests: the people tasks and docs show and offer (assignees, mentions). Guests have only chat. */
export function useTeamMembers(workspaceId: string | null) {
  return useQuery({ ...membersQueryOptions(workspaceId), select: withoutGuests })
}

function membersQueryOptions(workspaceId: string | null) {
  return {
    queryKey: queryKeys.members(workspaceId ?? ''),
    enabled: Boolean(workspaceId),
    queryFn: async () => {
      const page = await fetchAllPages(async (cursor) => {
        const { data } = await listMembers({
          client: apiClient,
          path: { workspace_id: workspaceId! },
          query: { limit: 100, cursor },
          throwOnError: true,
        })
        return required(data, 'Members response was empty.')
      })
      return page.items.map(memberFromRecord)
    },
  }
}

export function useInvitations(workspaceId: string | null) {
  return useQuery({
    queryKey: queryKeys.invitations(workspaceId ?? ''),
    enabled: Boolean(workspaceId),
    queryFn: async () => {
      return fetchAllPages(async (cursor) => {
        const { data } = await listInvitations({
          client: apiClient,
          path: { workspace_id: workspaceId! },
          query: { limit: 100, cursor },
          throwOnError: true,
        })
        return required(data, 'Invitations response was empty.')
      })
    },
  })
}

/** Bytes of files the workspace stores, and its quota (`null` is unlimited); admins also get a page of the largest
    files, from `offset`. */
export function useWorkspaceStorage(workspaceId: string, offset = 0) {
  return useQuery({
    queryKey: [...queryKeys.workspaceStorage(workspaceId), offset],
    // the page stays while the next one loads
    placeholderData: keepPreviousData,
    queryFn: async () => {
      const { data } = await getWorkspaceStorage({ client: apiClient, path: { workspace_id: workspaceId }, query: { files: STORAGE_FILES_PAGE, offset }, throwOnError: true })
      return required(data, 'Workspace storage response was empty.')
    },
  })
}

/** Deletes a stored file for an admin; where it was used, it then shows as a deleted file. */
export function useDeleteStorageFile(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (fileId: string) => {
      await deleteStorageFile({ client: apiClient, path: { workspace_id: workspaceId, file_id: fileId }, throwOnError: true })
    },
    onSettled: () => queryClient.invalidateQueries({ queryKey: queryKeys.workspaceStorage(workspaceId) }),
  })
}

/** The workspace's own S3 bucket. Polls while files move into it or back out of it. */
export function useWorkspaceBucket(workspaceId: string, enabled: boolean) {
  return useQuery({
    queryKey: queryKeys.workspaceBucket(workspaceId),
    queryFn: async () => {
      const { data } = await getWorkspaceBucket({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })
      return required(data, 'Workspace bucket response was empty.')
    },
    enabled,
    refetchInterval: (query) => {
      const bucket = query.state.data
      if (bucket?.checking) return 1000
      return bucket && (bucket.files_to_move > 0 || bucket.removing) ? 5000 : false
    },
  })
}

function useWorkspaceBucketWrite<T>(workspaceId: string, write: (body: T) => Promise<WorkspaceBucketView | undefined>) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (body: T) => required(await write(body), 'Workspace bucket response was empty.'),
    onSuccess: (bucket) => queryClient.setQueryData(queryKeys.workspaceBucket(workspaceId), bucket),
  })
}

export function useSaveWorkspaceBucket(workspaceId: string) {
  return useWorkspaceBucketWrite(workspaceId, async (body: S3Body) =>
    (await saveWorkspaceBucket({ client: apiClient, path: { workspace_id: workspaceId }, body, throwOnError: true })).data)
}

export function useRemoveWorkspaceBucket(workspaceId: string) {
  return useWorkspaceBucketWrite(workspaceId, async (_: void) =>
    (await removeWorkspaceBucket({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })).data)
}

export function useCreateWorkspace() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (name: string) => {
      const { data } = await createWorkspace({ client: apiClient, body: { name }, throwOnError: true })
      return required(data, 'Create workspace response was empty.')
    },
    onSuccess: (workspace) => {
      queryClient.setQueryData(queryKeys.workspaces, (items: unknown) =>
        Array.isArray(items) ? [...items, workspace] : [workspace])
      // The first workspace starts the account's trial.
      void queryClient.invalidateQueries({ queryKey: queryKeys.accountTrial })
    },
  })
}

export function useCreateInvitation(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (body: InvitationBody) => {
      const { data } = await createInvitation({
        client: apiClient,
        path: { workspace_id: workspaceId },
        body,
        throwOnError: true,
      })
      return required(data, 'Invitation response was empty.')
    },
    onSuccess: () => void queryClient.invalidateQueries({ queryKey: queryKeys.invitations(workspaceId) }),
  })
}

export function useChangeMemberRole(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (input: { membershipId: string; version: number; role: RoleBody }) => {
      await changeMemberRole({
        client: apiClient,
        path: { workspace_id: workspaceId, membership_id: input.membershipId },
        body: { expected_version: input.version, role: input.role },
        throwOnError: true,
      })
    },
    onSuccess: () => void queryClient.invalidateQueries({ queryKey: queryKeys.members(workspaceId) }),
  })
}

export function useWorkspaceRoles(workspaceId: string, enabled = true) {
  return useQuery({
    queryKey: queryKeys.roles(workspaceId),
    enabled,
    queryFn: async () => {
      const { data } = await listRoles({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })
      return required(data, 'Roles response was empty.')
    },
  })
}

/** A role's name and member count show on member rows and the roles list, so both refetch after a change. */
function useInvalidateRolesAndMembers(workspaceId: string) {
  const queryClient = useQueryClient()
  return () => Promise.all([
    queryClient.invalidateQueries({ queryKey: queryKeys.roles(workspaceId) }),
    queryClient.invalidateQueries({ queryKey: queryKeys.members(workspaceId) }),
  ])
}

export function useCreateWorkspaceRole(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (body: RoleCreateBody) => {
      const { data } = await createRole({ client: apiClient, path: { workspace_id: workspaceId }, body, throwOnError: true })
      return required(data, 'Create role response was empty.')
    },
    onSuccess: () => void queryClient.invalidateQueries({ queryKey: queryKeys.roles(workspaceId) }),
  })
}

export function useUpdateWorkspaceRole(workspaceId: string) {
  const invalidate = useInvalidateRolesAndMembers(workspaceId)
  return useMutation({
    mutationFn: async (input: { roleId: string; body: RoleUpdateBody }) => {
      const { data } = await updateRole({ client: apiClient, path: { workspace_id: workspaceId, role_id: input.roleId }, body: input.body, throwOnError: true })
      return required(data, 'Update role response was empty.')
    },
    onSuccess: () => void invalidate(),
  })
}

/** Its members become ordinary members. */
export function useDeleteWorkspaceRole(workspaceId: string) {
  const invalidate = useInvalidateRolesAndMembers(workspaceId)
  return useMutation({
    mutationFn: async (roleId: string) => {
      await deleteRole({ client: apiClient, path: { workspace_id: workspaceId, role_id: roleId }, throwOnError: true })
    },
    onSuccess: () => void invalidate(),
  })
}

/** Members' direct permissions in single projects, such as a project's creator managing it. Needs `roles.manage`. */
export function useProjectGrants(workspaceId: string, enabled = true) {
  return useQuery({
    queryKey: queryKeys.projectGrants(workspaceId),
    enabled,
    queryFn: async () => {
      const { data } = await listProjectGrants({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })
      return required(data, 'Project access response was empty.')
    },
  })
}

/** Replaces a member's direct permissions in one project; the workspace refetches so its `project_permissions` follow. */
export function useSetProjectGrant(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (body: ProjectGrantBody) => {
      await setProjectGrant({ client: apiClient, path: { workspace_id: workspaceId }, body, throwOnError: true })
    },
    onSuccess: () => Promise.all([
      queryClient.invalidateQueries({ queryKey: queryKeys.projectGrants(workspaceId) }),
      queryClient.invalidateQueries({ queryKey: queryKeys.workspaces }),
    ]),
  })
}

/** Takes all of a member's direct permissions in one project; the workspace refetches so its `project_permissions` follow. */
export function useRevokeProjectGrant(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (input: { projectId: string; userId: string }) => {
      await revokeProjectGrant({ client: apiClient, path: { workspace_id: workspaceId, project_id: input.projectId, user_id: input.userId }, throwOnError: true })
    },
    onSuccess: () => Promise.all([
      queryClient.invalidateQueries({ queryKey: queryKeys.projectGrants(workspaceId) }),
      queryClient.invalidateQueries({ queryKey: queryKeys.workspaces }),
    ]),
  })
}

/** Gives an ordinary member a custom role, or takes it away with `roleId: null`. */
export function useSetMemberCustomRole(workspaceId: string) {
  const invalidate = useInvalidateRolesAndMembers(workspaceId)
  return useMutation({
    mutationFn: async (input: { membershipId: string; version: number; roleId: string | null }) => {
      await setMemberCustomRole({
        client: apiClient,
        path: { workspace_id: workspaceId, membership_id: input.membershipId },
        body: { role_id: input.roleId, expected_version: input.version },
        throwOnError: true,
      })
    },
    onSuccess: () => void invalidate(),
  })
}

export function useRemoveMember(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (input: { membershipId: string; version: number }) => {
      await removeMember({
        client: apiClient,
        path: { workspace_id: workspaceId, membership_id: input.membershipId },
        query: { expected_version: input.version },
        throwOnError: true,
      })
    },
    onSuccess: () => void queryClient.invalidateQueries({ queryKey: queryKeys.members(workspaceId) }),
  })
}

export function useTransferOwnership(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (input: { membershipId: string; membershipVersion: number; workspaceVersion: number }) => {
      await transferOwnership({
        client: apiClient,
        path: { workspace_id: workspaceId },
        body: {
          membership_id: input.membershipId,
          membership_version: input.membershipVersion,
          expected_version: input.workspaceVersion,
        },
        throwOnError: true,
      })
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.workspaces })
      void queryClient.invalidateQueries({ queryKey: queryKeys.members(workspaceId) })
    },
  })
}

export function useRenameWorkspace(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (input: { name: string; version: number }) => {
      const { data } = await renameWorkspace({
        client: apiClient,
        path: { workspace_id: workspaceId },
        body: { expected_version: input.version, name: input.name },
        throwOnError: true,
      })
      return required(data, 'Rename workspace response was empty.')
    },
    onSuccess: (workspace) => queryClient.setQueryData(queryKeys.workspaces, (items: unknown) =>
      Array.isArray(items) ? items.map((item) => typeof item === 'object' && item && 'id' in item && item.id === workspaceId ? workspace : item) : items),
  })
}

/** Replaces the built-in task properties the workspace hides (Settings, Task fields). */
export function useSetHiddenTaskProperties(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (hidden: OptionalTaskProperty[]) => {
      const { data } = await setTaskProperties({ client: apiClient, path: { workspace_id: workspaceId }, body: { hidden }, throwOnError: true })
      return required(data, 'Task properties response was empty.')
    },
    onSuccess: (workspace) => queryClient.setQueryData(queryKeys.workspaces, (items: unknown) =>
      Array.isArray(items) ? items.map((item) => typeof item === 'object' && item && 'id' in item && item.id === workspaceId ? workspace : item) : items),
  })
}

export function useInvitationPreview(token: string | null) {
  return useQuery({
    queryKey: ['invitation-preview', token],
    enabled: !!token,
    retry: false,
    gcTime: 0,
    queryFn: async () => {
      const { data } = await previewInvitation({ client: apiClient, body: { token: token! }, throwOnError: true })
      return required(data, 'Invitation preview response was empty.')
    },
  })
}

export function useAcceptInvitation() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (body: AcceptBody) => {
      const { data } = await acceptInvitation({ client: apiClient, body, throwOnError: true })
      return required(data, 'Invitation acceptance response was empty.')
    },
    onSuccess: async () => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: queryKeys.currentUser }),
        queryClient.invalidateQueries({ queryKey: queryKeys.workspaces }),
      ])
    },
  })
}

export function useRevokeInvitation(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (invitationId: string) => {
      await revokeInvitation({
        client: apiClient,
        path: { workspace_id: workspaceId, invitation_id: invitationId },
        throwOnError: true,
      })
    },
    onSuccess: () => void queryClient.invalidateQueries({ queryKey: queryKeys.invitations(workspaceId) }),
  })
}

export function useDeleteWorkspace(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (version: number) => {
      await deleteWorkspace({
        client: apiClient,
        path: { workspace_id: workspaceId },
        query: { expected_version: version },
        throwOnError: true,
      })
    },
    onSuccess: () => forgetWorkspace(queryClient, workspaceId),
  })
}

/** Removes the caller's own membership. The workspace's owner must transfer ownership first. */
export function useLeaveWorkspace(workspaceId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (membership: { membershipId: string; version: number }) => {
      await removeMember({
        client: apiClient,
        path: { workspace_id: workspaceId, membership_id: membership.membershipId },
        query: { expected_version: membership.version },
        throwOnError: true,
      })
    },
    onSuccess: () => forgetWorkspace(queryClient, workspaceId),
  })
}

/** Drops a workspace the user no longer has (deleted, or left) from the cache and the saved selection. */
async function forgetWorkspace(queryClient: QueryClient, workspaceId: string) {
  await queryClient.cancelQueries({ queryKey: queryKeys.workspaces })
  await queryClient.cancelQueries({ queryKey: queryKeys.workspace(workspaceId) })
  queryClient.removeQueries({ queryKey: queryKeys.workspace(workspaceId) })
  queryClient.setQueryData<WorkspaceRecord[]>(queryKeys.workspaces, (items) =>
    items?.filter((item) => item.id !== workspaceId))
  if (window.localStorage.getItem('orbit:selected_workspace') === workspaceId) {
    window.localStorage.removeItem('orbit:selected_workspace')
  }
}
