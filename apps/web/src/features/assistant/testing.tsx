// Test helpers of the assistant feature: a fetch that answers by path, and fixtures.
import type { ReactNode } from 'react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router'
import { WorkspaceContext } from '@/features/workspaces/workspaceContext'
import { testWorkspace } from '@/test/workspace'

export const project = { id: 'project-1', workspace_id: 'workspace-1', name: 'Launch', key: 'ENG', color: '#e0457b', created_at: '', updated_at: '', version: 1 }
export const taskRecord = {
  id: 'task-1', workspace_id: 'workspace-1', project_id: 'project-1', status_id: 'todo', number: 12, title: 'Fix the login page', description: '',
  position: 0, priority: 'none', assignee_ids: [], creator_id: 'user-1', label_ids: [], created_at: '', updated_at: '', version: 1, duplicate_of: null, blocked: false,
}

type Route = (url: URL, request: Request) => Response | undefined | Promise<Response | undefined>

/** Answers each request with the first route that returns a response, else an empty page. Returns the requests. */
export function stubFetch(...routes: Route[]): Request[] {
  const requests: Request[] = []
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const request = input instanceof Request ? input : new Request(new URL(String(input), 'http://localhost'), init)
    requests.push(request)
    const url = new URL(request.url)
    for (const route of routes) {
      const response = await route(url, request)
      if (response) return response
    }
    if (url.pathname.endsWith('/projects')) return Response.json({ items: [project], next_cursor: null })
    if (/\/tasks\/task-1$/.test(url.pathname)) return Response.json(taskRecord)
    return Response.json({ items: [], next_cursor: null })
  }) as unknown as typeof fetch
  return requests
}

export function Wrapper({ children, client }: { children: ReactNode; client?: QueryClient }) {
  const workspace = testWorkspace()
  const queries = client ?? new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return (
    <QueryClientProvider client={queries}>
      <MemoryRouter>
        <WorkspaceContext.Provider value={{ workspace, workspaces: [workspace], selectWorkspace: () => {} }}>{children}</WorkspaceContext.Provider>
      </MemoryRouter>
    </QueryClientProvider>
  )
}
