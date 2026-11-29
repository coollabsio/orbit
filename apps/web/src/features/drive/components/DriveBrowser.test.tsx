import { afterEach, expect, test } from 'bun:test'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, fireEvent, render, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, useLocation } from 'react-router'
import type { WorkspaceRecord } from '@orbit/api/generated/types.gen'
import { WorkspaceContext } from '@/features/workspaces/workspaceContext'
import { DriveBrowser, type DriveSource } from './DriveBrowser'

const originalFetch = globalThis.fetch
afterEach(() => {
  cleanup()
  globalThis.fetch = originalFetch
})

const item = (id: string, over: Record<string, unknown> = {}) => ({
  id, drive_id: 'd1', parent_id: null, kind: 'file', name: id, media_type: 'text/plain', byte_size: 10, status: 'ready', version: 1,
  created_at: '2026-11-01T00:00:00Z', updated_at: '2026-11-02T00:00:00Z', created_by: 'u1', updated_by: 'u1', trashed_at: null, role: 'owner', ...over,
})

const drive = { id: 'd1', kind: 'personal', name: null, owner_user_id: 'u1', role: 'owner', version: 1, workspace_id: 'w1', created_at: '', updated_at: '', created_by: 'u1', deleted_at: null, icon: null, project_id: null }

const member = (userId: string, name: string) => ({ id: `m-${userId}`, user_id: userId, display_name: name, email: `${userId}@example.com`, role: 'member', avatar_url: null })

function mount(source: DriveSource, items: unknown[], members: unknown[] = []) {
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL((input as Request).url)
    if (url.pathname.endsWith('/drive/drives')) return Response.json({ items: [drive] })
    if (url.pathname.endsWith('/members')) return Response.json({ items: members, next_cursor: null })
    if (url.pathname.endsWith('/trash')) return Response.json({ items })
    return Response.json({ items, next_cursor: null })
  }) as unknown as typeof fetch
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const workspace = { id: 'w1' } as WorkspaceRecord
  const Where = () => {
    const { pathname, search } = useLocation()
    return <output data-testid="where">{pathname + search}</output>
  }
  return render(
    <QueryClientProvider client={client}>
      <WorkspaceContext value={{ workspace, workspaces: [workspace], selectWorkspace: () => {} }}>
        <MemoryRouter initialEntries={['/drive']}>
          <DriveBrowser source={source} />
          <Where />
        </MemoryRouter>
      </WorkspaceContext>
    </QueryClientProvider>,
  )
}

const rowOf = (screen: ReturnType<typeof mount>, name: string) => screen.getByText(name).closest('[data-item-id]') as HTMLElement

test('shift-click selects a range', async () => {
  const screen = mount({ kind: 'folder', driveId: 'd1' }, [item('a'), item('b'), item('c'), item('d')])
  await waitFor(() => expect(screen.getByText('a')).toBeTruthy())
  fireEvent.click(rowOf(screen, 'a'))
  fireEvent.click(rowOf(screen, 'c'), { shiftKey: true })
  expect(['a', 'b', 'c', 'd'].map((name) => rowOf(screen, name).getAttribute('aria-selected'))).toEqual(['true', 'true', 'true', 'false'])
  fireEvent.click(rowOf(screen, 'd'), { ctrlKey: true })
  expect(rowOf(screen, 'd').getAttribute('aria-selected')).toBe('true')
})

test('processing item shows spinner and is not openable', async () => {
  const screen = mount({ kind: 'folder', driveId: 'd1' }, [item('busy', { status: 'processing' }), item('ready')])
  await waitFor(() => expect(screen.getByText('busy')).toBeTruthy())
  expect(within(rowOf(screen, 'busy')).getByLabelText('Processing')).toBeTruthy()
  fireEvent.doubleClick(rowOf(screen, 'busy'))
  expect(screen.getByTestId('where').textContent).toBe('/drive')
  fireEvent.doubleClick(rowOf(screen, 'ready'))
  expect(screen.getByTestId('where').textContent).toBe('/drive?file=ready')
})

test('recent keeps the server order until a column is chosen', async () => {
  const hits = ['zeta', 'alpha', 'mid'].map((name) => ({ item: item(name), path: [] }))
  const screen = mount({ kind: 'recent' }, hits)
  await waitFor(() => expect(screen.getByText('zeta')).toBeTruthy())
  const order = () => [...screen.container.querySelectorAll('[data-item-id]')].map((row) => row.getAttribute('data-item-id'))
  expect(order()).toEqual(['zeta', 'alpha', 'mid'])
  await userEvent.click(screen.getByRole('button', { name: 'Name' }))
  expect(order()).toEqual(['alpha', 'mid', 'zeta'])
})

test('an item from a drive outside the list shows who added it as owner', async () => {
  const screen = mount({ kind: 'shared' }, [item('theirs', { drive_id: 'other', created_by: 'u2' })], [member('u2', 'Orbit Member')])
  await waitFor(() => expect(within(rowOf(screen, 'theirs')).getByText('Orbit Member')).toBeTruthy())
  expect(screen.queryByText('Shared drive')).toBeNull()
})

test('trash view offers restore and delete forever only', async () => {
  const screen = mount({ kind: 'trash', driveId: 'd1' }, [item('gone', { trashed_at: '2026-11-03T00:00:00Z' })])
  await waitFor(() => expect(screen.getByText('gone')).toBeTruthy())
  await userEvent.click(within(rowOf(screen, 'gone')).getByLabelText('Actions for gone'))
  const names = (await screen.findAllByRole('menuitem')).map((entry) => entry.textContent)
  expect(names).toEqual(['Restore', 'Delete forever'])
})

function mountWithCalls(items: unknown[]) {
  const calls: { method: string; path: string; body: string }[] = []
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const request = input as Request
    const url = new URL(request.url)
    if (request.method !== 'GET') {
      calls.push({ method: request.method, path: url.pathname, body: await request.text() })
      return Response.json({ items: [] })
    }
    if (url.pathname.endsWith('/drive/drives')) return Response.json({ items: [drive] })
    if (url.pathname.endsWith('/members')) return Response.json({ items: [], next_cursor: null })
    return Response.json({ items, next_cursor: null })
  }) as unknown as typeof fetch
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const workspace = { id: 'w1' } as WorkspaceRecord
  const Where = () => <output data-testid="where">{useLocation().pathname}</output>
  const screen = render(
    <QueryClientProvider client={client}>
      <WorkspaceContext value={{ workspace, workspaces: [workspace], selectWorkspace: () => {} }}>
        <MemoryRouter initialEntries={['/drive']}>
          <DriveBrowser source={{ kind: 'folder', driveId: 'd1' }} />
          <Where />
        </MemoryRouter>
      </WorkspaceContext>
    </QueryClientProvider>,
  )
  return { screen, calls }
}

test('Enter on a menu item does not open the selected item', async () => {
  const { screen } = mountWithCalls([item('a')])
  await waitFor(() => expect(screen.getByText('a')).toBeTruthy())
  fireEvent.click(rowOf(screen, 'a'))
  await userEvent.click(within(rowOf(screen, 'a')).getByLabelText('Actions for a'))
  const details = await screen.findByRole('menuitem', { name: 'Details' })
  fireEvent.keyDown(details, { key: 'Enter' })
  expect(screen.getByTestId('where').textContent).toBe('/drive')
})

test('Delete trashes the selection', async () => {
  const { screen, calls } = mountWithCalls([item('a'), item('b'), item('c')])
  await waitFor(() => expect(screen.getByText('a')).toBeTruthy())
  fireEvent.click(rowOf(screen, 'a'))
  fireEvent.click(rowOf(screen, 'b'), { ctrlKey: true })
  fireEvent.keyDown(screen.getByRole('region', { name: 'Files' }), { key: 'Delete' })
  await waitFor(() => expect(calls.length).toBe(1))
  expect(calls[0]!.path).toBe('/api/v1/workspaces/w1/drive/items/trash')
  expect(JSON.parse(calls[0]!.body).item_ids.sort()).toEqual(['a', 'b'])
})

test('dragging items onto a folder row moves them', async () => {
  const { screen, calls } = mountWithCalls([item('f', { kind: 'folder', media_type: null }), item('a')])
  await waitFor(() => expect(screen.getByText('a')).toBeTruthy())
  const data = new Map<string, string>()
  const dataTransfer = { types: ['application/x-orbit-drive'], files: [], setData: (k: string, v: string) => data.set(k, v), effectAllowed: '' }
  fireEvent.dragStart(rowOf(screen, 'a'), { dataTransfer })
  fireEvent.dragOver(rowOf(screen, 'f'), { dataTransfer })
  fireEvent.drop(rowOf(screen, 'f'), { dataTransfer })
  await waitFor(() => expect(calls.length).toBe(1))
  expect(calls[0]!.path).toBe('/api/v1/workspaces/w1/drive/items/move')
  expect(JSON.parse(calls[0]!.body)).toEqual({ drive_id: 'd1', item_ids: ['a'], parent_id: 'f' })
})
