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
  const { pathname, search } = useLocation()
  return <output data-testid="where">{pathname + search}</output>
}

function open(respond: () => Response, entry = '/drive/folder/i1', driveIds = ['d1']) {
  globalThis.fetch = (async (input: RequestInfo | URL) =>
    new URL((input as Request).url).pathname.endsWith('/drive/drives') ? Response.json({ items: driveIds.map((id) => ({ id })) }) : respond()) as unknown as typeof fetch
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const workspace = { id: 'w1' } as WorkspaceRecord
  return render(
    <QueryClientProvider client={client}>
      <WorkspaceContext value={{ workspace, workspaces: [workspace], selectWorkspace: () => {} }}>
        <MemoryRouter initialEntries={[entry]}>
          <Routes>
            <Route path="drive/folder/:folderId" element={<DrivePage view="folder" />} />
            <Route path="drive/file/:itemId" element={<DrivePage view="file" />} />
            <Route path="*" element={<Where />} />
          </Routes>
        </MemoryRouter>
      </WorkspaceContext>
    </QueryClientProvider>,
  )
}

const view = (kind: string, parent_id: string | null = null) => Response.json({ item: { id: 'i1', drive_id: 'd1', parent_id, kind }, path: [], role: 'owner', starred: false })

test('a folder link opens the folder in its drive', async () => {
  const screen = open(() => view('folder'))
  await waitFor(() => expect(screen.getByTestId('where').textContent).toBe('/drive/d1/i1'))
})

test('a file behind a folder link opens the file', async () => {
  const screen = open(() => view('file'))
  await waitFor(() => expect(screen.getByTestId('where').textContent).toBe('/drive/d1?file=i1'))
})

test('a file link opens the file over its folder, or over Shared with me when its drive is not the caller’s', async () => {
  let screen = open(() => view('file', 'f1'), '/drive/file/i1')
  await waitFor(() => expect(screen.getByTestId('where').textContent).toBe('/drive/d1/f1?file=i1'))
  screen.unmount()
  screen = open(() => view('file', 'f1'), '/drive/file/i1', [])
  await waitFor(() => expect(screen.getByTestId('where').textContent).toBe('/drive/shared?file=i1'))
})

test('an unknown folder shows the not-found state', async () => {
  const screen = open(() =>
    Response.json({ type: 'about:blank', title: 'Not found', status: 404, code: 'not_found', detail: 'x', instance: '/', request_id: 'r' }, { status: 404, headers: { 'content-type': 'application/problem+json' } }),
  )
  await waitFor(() => expect(screen.getByText('Folder not found')).toBeTruthy())
})
