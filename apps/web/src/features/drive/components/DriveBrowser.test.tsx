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

function mount(source: DriveSource, items: unknown[]) {
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL((input as Request).url)
    if (url.pathname.endsWith('/drive/drives')) return Response.json({ items: [drive] })
    if (url.pathname.endsWith('/members')) return Response.json({ items: [], next_cursor: null })
    if (url.pathname.endsWith('/trash')) return Response.json({ items })
    return Response.json({ items, next_cursor: null })
  }) as unknown as typeof fetch
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const workspace = { id: 'w1' } as WorkspaceRecord
  const Where = () => <output data-testid="where">{useLocation().pathname}</output>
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
  expect(screen.getByTestId('where').textContent).toBe('/drive/file/ready')
})

test('trash view offers restore and delete forever only', async () => {
  const screen = mount({ kind: 'trash', driveId: 'd1' }, [item('gone', { trashed_at: '2026-11-03T00:00:00Z' })])
  await waitFor(() => expect(screen.getByText('gone')).toBeTruthy())
  await userEvent.click(within(rowOf(screen, 'gone')).getByLabelText('Actions for gone'))
  const names = (await screen.findAllByRole('menuitem')).map((entry) => entry.textContent)
  expect(names).toEqual(['Restore', 'Delete forever'])
})
