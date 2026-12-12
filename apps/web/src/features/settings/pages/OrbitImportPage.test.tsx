import { afterEach, expect, test } from 'bun:test'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, render, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, Route, Routes } from 'react-router'
import type { OrbitImport, OrbitImportTree } from '@orbit/api/generated/types.gen'
import { queryKeys } from '@/api/queryKeys'
import { WorkspaceContext } from '@/features/workspaces/workspaceContext'
import { testWorkspace } from '@/test/workspace'
import { OrbitImportPage } from './OrbitImportPage'

const originalFetch = globalThis.fetch
afterEach(() => {
  cleanup()
  globalThis.fetch = originalFetch
})

const tree: OrbitImportTree = {
  projects: [],
  teamspaces: [],
  channels: [],
  private_page_count: 0, custom_page_count: 0,
  drives: [
    { id: 'dr1', name: 'Design', kind: 'shared', item_count: 12 },
    { id: 'dr2', name: 'My Drive', owner_name: 'Ada', kind: 'personal', item_count: 3 },
  ],
}

const item = { id: 'imp1', status: 'ready', mode: 'full', source: { url: 'https://o.example', workspace_name: 'Old' }, progress: { done: 0, total: 0, failed: 0 }, report: null, error: null, tree } as unknown as OrbitImport

test('the selected drives are sent as drive_ids', async () => {
  const bodies: unknown[] = []
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const request = new Request(input, init)
    bodies.push(await request.json())
    return Response.json({ ...item, status: 'queued' })
  }) as unknown as typeof fetch
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity }, mutations: { retry: false } } })
  client.setQueryData(queryKeys.orbitImports.detail('workspace-1', 'imp1'), item)
  client.setQueryData(queryKeys.orbitImports.tree('workspace-1', 'imp1'), tree)
  const workspace = testWorkspace('owner')
  const view = render(
    <QueryClientProvider client={client}>
      <WorkspaceContext value={{ workspace, workspaces: [workspace], selectWorkspace: () => {} }}>
        <MemoryRouter initialEntries={['/settings/import/orbit/imp1']}>
          <Routes>
            <Route path="/settings/import/orbit/:importId?" element={<OrbitImportPage />} />
          </Routes>
        </MemoryRouter>
      </WorkspaceContext>
    </QueryClientProvider>,
  )
  await view.findByText('Design')
  await userEvent.click(view.getByLabelText('Select My Drive — Ada'))
  await userEvent.click(view.getByRole('button', { name: 'Import' }))
  await waitFor(() => expect(bodies.length).toBe(1))
  expect((bodies[0] as { selection: { drive_ids: string[] } }).selection.drive_ids).toEqual(['dr1'])
})
