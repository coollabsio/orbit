import { afterEach, expect, test } from 'bun:test'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, cleanup, render, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { Link, MemoryRouter, useLocation } from 'react-router'
import type { WorkspaceRecord } from '@orbit/api/generated/types.gen'
import { WorkspaceContext } from '@/features/workspaces/workspaceContext'
import { DriveFileOverlay } from './DriveFileOverlay'

const originalFetch = globalThis.fetch
afterEach(() => {
  cleanup()
  globalThis.fetch = originalFetch
})

const item = (id: string) => ({
  id, drive_id: 'd1', parent_id: 'f1', kind: 'file', name: `${id}.png`, media_type: 'image/png', byte_size: 10, status: 'ready', version: 1,
  created_at: '2026-11-01T00:00:00Z', updated_at: '2026-11-02T00:00:00Z', created_by: 'u1', updated_by: 'u1', trashed_at: null, role: 'owner',
})

let lastClient: QueryClient

function open(entry: string | { pathname: string; search: string; state: unknown }) {
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL((input as Request).url)
    if (url.pathname.endsWith('/drive/drives')) return Response.json({ items: [] })
    if (url.pathname.endsWith('/members')) return Response.json({ items: [{ id: 'm1', user_id: 'u1', display_name: 'Orbit Member', email: 'u1@example.com', role: 'member', avatar_url: null }], next_cursor: null })
    if (url.pathname.endsWith('/view')) return new Response(null, { status: 204 })
    if (url.pathname.endsWith('/d1/items')) return Response.json({ items: [item('a'), item('b')], next_cursor: null })
    if (url.pathname.endsWith('/gone')) return Response.json({ title: 'Not found', status: 404 }, { status: 404, headers: { 'content-type': 'application/problem+json' } })
    const id = url.pathname.split('/').at(-1)!
    return Response.json({ item: id === 'folder' ? { ...item(id), kind: 'folder' } : item(id), path: [], role: 'owner', starred: false })
  }) as unknown as typeof fetch
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  lastClient = client
  const workspace = { id: 'w1' } as WorkspaceRecord
  const Where = () => {
    const { pathname, search } = useLocation()
    return <output data-testid="where">{pathname + search}</output>
  }
  const screen = render(
    <QueryClientProvider client={client}>
      <WorkspaceContext value={{ workspace, workspaces: [workspace], selectWorkspace: () => {} }}>
        <MemoryRouter initialEntries={['/drive', '/drive/d1/f1', entry]} initialIndex={2}>
          <p>The folder</p>
          <Where />
          <Link to="/drive/recent">Recent</Link>
          <DriveFileOverlay />
        </MemoryRouter>
      </WorkspaceContext>
    </QueryClientProvider>,
  )
  return screen
}

test('a cold link, then next, then Close leaves the folder', async () => {
  const screen = open('/drive/d1/f1?file=a')
  await waitFor(() => expect(document.querySelector('[data-viewer]')).not.toBeNull())
  await waitFor(() => expect((document.querySelector('button[aria-label="Next file"]') as HTMLButtonElement | null)?.disabled).toBe(false))
  await userEvent.click(document.querySelector('button[aria-label="Next file"]')!)
  await waitFor(() => expect(screen.getByTestId('where').textContent).toBe('/drive/d1/f1?file=b'))
  expect(screen.getByText('The folder')).toBeTruthy()
  await userEvent.click(document.querySelector('button[aria-label="Close"]')!)
  await waitFor(() => expect(screen.getByTestId('where').textContent).toBe('/drive/d1/f1'))
  await waitFor(() => expect(document.querySelector('[data-viewer]')).toBeNull())
})

test('a file opened from the browser closes with history back', async () => {
  const screen = open({ pathname: '/drive/recent', search: '?file=a', state: { fromBrowser: true, siblings: [item('a'), item('b')] } })
  await waitFor(() => expect(document.querySelector('[data-viewer]')).not.toBeNull())
  await userEvent.click(document.querySelector('button[aria-label="Next file"]')!)
  await waitFor(() => expect(screen.getByTestId('where').textContent).toBe('/drive/recent?file=b'))
  await userEvent.click(document.querySelector('button[aria-label="Close"]')!)
  await waitFor(() => expect(screen.getByTestId('where').textContent).toBe('/drive/d1/f1'))
})

test('a file that is gone says so in the overlay, which still closes', async () => {
  const screen = open('/drive/d1/f1?file=gone')
  await waitFor(() => expect(screen.getByRole('alert').textContent).toMatch(/File not found/))
  await userEvent.keyboard('{Escape}')
  await waitFor(() => expect(screen.getByTestId('where').textContent).toBe('/drive/d1/f1'))
})

test('a refetch that fails keeps the open file', async () => {
  open('/drive/d1/f1?file=a')
  await waitFor(() => expect(document.querySelector('[data-viewer="image"]')).not.toBeNull())
  globalThis.fetch = (async () => Response.json({ title: 'Down', status: 503 }, { status: 503, headers: { 'content-type': 'application/problem+json' } })) as unknown as typeof fetch
  await act(async () => {
    await lastClient.refetchQueries()
    // the query client tells the components a moment later
    await new Promise((resolve) => setTimeout(resolve, 20))
  })
  expect(lastClient.getQueryCache().getAll().some((query) => query.state.status === 'error')).toBe(true)
  expect(document.querySelector('[data-viewer="image"]')).not.toBeNull()
})

test('the details of a file in a drive the caller is not in say who added it', async () => {
  const screen = open('/drive/shared?file=a')
  await waitFor(() => expect(document.querySelector('button[aria-label="Details"]')).not.toBeNull())
  await userEvent.click(document.querySelector('button[aria-label="Details"]')!)
  await waitFor(() => expect(screen.getByText('Orbit Member')).toBeTruthy())
  await waitFor(() => expect(screen.getByText('Shared with me')).toBeTruthy())
})

test('the link of a folder leads to the folder and lets go of the page', async () => {
  const screen = open('/drive/d1?file=folder')
  await waitFor(() => expect(screen.getByTestId('where').textContent).toBe('/drive/d1/folder'))
  await userEvent.click(screen.getByText('Recent'))
  expect(screen.getByTestId('where').textContent).toBe('/drive/recent')
})

test('a second close before the first one has run goes back once', async () => {
  const screen = open({ pathname: '/drive/recent', search: '?file=a', state: { fromBrowser: true, siblings: [item('a')] } })
  await waitFor(() => expect(document.querySelector('button[aria-label="Close"]')).not.toBeNull())
  const closeButton = document.querySelector<HTMLButtonElement>('button[aria-label="Close"]')!
  act(() => {
    closeButton.click()
    closeButton.click()
  })
  await waitFor(() => expect(screen.getByTestId('where').textContent).toBe('/drive/d1/f1'))
})
