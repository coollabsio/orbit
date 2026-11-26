import { afterEach, expect, test } from 'bun:test'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, waitFor } from '@testing-library/react'
import { MemoryRouter, Route, Routes, useLocation } from 'react-router'
import type { WorkspaceRecord } from '@orbit/api/generated/types.gen'
import { WorkspaceContext } from '@/features/workspaces/workspaceContext'
import { DrivePage } from './DrivePage'

const originalFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = originalFetch
})

function Where() {
  return <output data-testid="where">{useLocation().pathname}</output>
}

function open(respond: () => Response) {
  globalThis.fetch = (async () => respond()) as unknown as typeof fetch
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const workspace = { id: 'w1' } as WorkspaceRecord
  return render(
    <QueryClientProvider client={client}>
      <WorkspaceContext value={{ workspace, workspaces: [workspace], selectWorkspace: () => {} }}>
        <MemoryRouter initialEntries={['/drive/folder/i1']}>
          <Routes>
            <Route path="drive/folder/:folderId" element={<DrivePage view="folder" />} />
            <Route path="*" element={<Where />} />
          </Routes>
        </MemoryRouter>
      </WorkspaceContext>
    </QueryClientProvider>,
  )
}

const view = (kind: string) => Response.json({ item: { id: 'i1', drive_id: 'd1', kind }, path: [], role: 'owner', starred: false })

test('a folder link opens the folder in its drive', async () => {
  const screen = open(() => view('folder'))
  await waitFor(() => expect(screen.getByTestId('where').textContent).toBe('/drive/d1/i1'))
})

test('a file behind a folder link opens the file', async () => {
  const screen = open(() => view('file'))
  await waitFor(() => expect(screen.getByTestId('where').textContent).toBe('/drive/file/i1'))
})

test('an unknown folder shows the not-found state', async () => {
  const screen = open(() =>
    Response.json({ type: 'about:blank', title: 'Not found', status: 404, code: 'not_found', detail: 'x', instance: '/', request_id: 'r' }, { status: 404, headers: { 'content-type': 'application/problem+json' } }),
  )
  await waitFor(() => expect(screen.getByText('Folder not found')).toBeTruthy())
})
