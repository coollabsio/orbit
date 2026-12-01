import { afterEach, expect, test } from 'bun:test'
import { QueryClient, QueryClientProvider, useQuery } from '@tanstack/react-query'
import { renderHook, waitFor } from '@testing-library/react'
import type { ReactNode } from 'react'
import { queryKeys } from '@/api/queryKeys'
import type { ProjectPermissions, ProjectRecord, WorkspaceRecord } from '@orbit/api/generated/types.gen'
import { workspacesQueryOptions } from '@/features/workspaces/api'
import { canIn } from '@/features/workspaces/permissions'
import { testWorkspace } from '@/test/workspace'
import { useCreateProject, useUpdateProject } from './projects'

const originalFetch = globalThis.fetch
afterEach(() => { globalThis.fetch = originalFetch })

const project: ProjectRecord = {
  id: 'project-1', workspace_id: 'workspace-1', name: 'Launch', key: 'ORB', color: '#e0457b',
  created_at: '', updated_at: '', version: 1, auto_close_parent: true, auto_close_sub_issues: true, private: false,
}

function withClient(client: QueryClient) {
  return ({ children }: { children: ReactNode }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>
}

test('a successful project update writes the bumped version into the projects cache without waiting for a refetch', async () => {
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const request = input as Request
    if (request.method === 'PATCH') {
      const body = (await request.json()) as { expected_version: number }
      return Response.json({ ...project, ...body, version: body.expected_version + 1 })
    }
    // The background refetch invalidateQueries triggers never resolves here: the cache write
    // on success must not depend on it.
    return new Promise<Response>(() => {})
  }) as unknown as typeof fetch

  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })
  client.setQueryData(queryKeys.projects('workspace-1'), [project])

  const { result } = renderHook(() => useUpdateProject('workspace-1', 'project-1'), { wrapper: withClient(client) })

  result.current.mutate({ name: 'Launch', key: 'ORB', color: '#e0457b', expected_version: 1, auto_close_parent: false })

  await waitFor(() => expect(result.current.isSuccess).toBeTrue())

  const cached = client.getQueryData<ProjectRecord[]>(queryKeys.projects('workspace-1'))
  expect(cached?.find((p) => p.id === 'project-1')?.version).toBe(2)
  expect(cached?.find((p) => p.id === 'project-1')?.auto_close_parent).toBeFalse()
})

test('creating a project refetches the workspace, so the creator manages the new project at once', async () => {
  let created = false
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const request = input as Request
    const path = new URL(request.url).pathname
    if (request.method === 'POST') {
      created = true
      return Response.json(project, { status: 201 })
    }
    if (path.endsWith('/projects')) return Response.json({ items: created ? [project] : [], next_cursor: null })
    const grants: ProjectPermissions[] = created ? [{ project_id: project.id, permissions: ['projects.manage'] }] : []
    return Response.json([testWorkspace('member', { project_permissions: grants })])
  }) as unknown as typeof fetch

  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity }, mutations: { retry: false } } })
  await client.fetchQuery(workspacesQueryOptions())
  const workspace = () => client.getQueryData<WorkspaceRecord[]>(workspacesQueryOptions().queryKey)![0]!
  expect(canIn(workspace(), 'projects.manage', project.id)).toBeFalse()

  // The app shell always observes the workspace list, as here.
  const { result } = renderHook(() => {
    useQuery(workspacesQueryOptions())
    return useCreateProject('workspace-1')
  }, { wrapper: withClient(client) })
  await result.current.mutateAsync({ name: 'Launch', isPrivate: true })

  // Resolved only after the refetch, so the caller can open the project's settings unlocked.
  expect(canIn(workspace(), 'projects.manage', project.id)).toBeTrue()
})
