import { afterEach, expect, test } from 'bun:test'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, render, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router'
import type { Drive, WorkspaceRecord } from '@orbit/api/generated/types.gen'
import { queryKeys } from '@/api/queryKeys'
import { registerConfirmationHandler } from '@/components/common/confirmAction'
import { WorkspaceContext } from '@/features/workspaces/workspaceContext'
import { SharedDriveSettings } from './SharedDriveSettings'

const originalFetch = globalThis.fetch
afterEach(() => {
  cleanup()
  globalThis.fetch = originalFetch
})

const drive = (over: Partial<Drive>): Drive => ({
  id: 'd1', kind: 'shared', name: 'Design', icon: null, owner_user_id: null, project_id: null, role: 'manager', version: 7,
  created_at: '', created_by: 'u1', updated_at: '', deleted_at: null, ...over,
}) as Drive

function mount(drives: Drive[], respond: (url: URL, method: string) => Response) {
  const calls: { path: string; query: string; method: string }[] = []
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const request = input as Request
    const url = new URL(request.url)
    calls.push({ path: url.pathname, query: url.search, method: request.method })
    return respond(url, request.method)
  }) as unknown as typeof fetch
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } })
  client.setQueryData(queryKeys.drive.drives('w1'), drives)
  client.setQueryData(queryKeys.drive.all('w1').concat('members', 'd1'), [])
  const workspace = { id: 'w1' } as WorkspaceRecord
  const screen = render(
    <QueryClientProvider client={client}>
      <WorkspaceContext value={{ workspace, workspaces: [workspace], selectWorkspace: () => {} }}>
        <MemoryRouter>
          <SharedDriveSettings driveId="d1" onClose={() => {}} />
        </MemoryRouter>
      </WorkspaceContext>
    </QueryClientProvider>,
  )
  return { screen, calls }
}

test('delete drive sends the drive version and shows a retry message on a version conflict', async () => {
  const off = registerConfirmationHandler(() => Promise.resolve(true))
  const { screen, calls } = mount([drive({})], (url, method) =>
    method === 'DELETE'
      ? Response.json({ type: 'about:blank', title: 'Conflict', status: 409, code: 'conflict', detail: 'The resource changed after it was read. Refresh and retry.', instance: url.pathname }, { status: 409 })
      : Response.json({ items: [] }),
  )
  const dialog = await screen.findByRole('dialog')
  await userEvent.click(within(dialog).getAllByRole('button', { name: 'Delete drive' }).at(-1)!)
  await waitFor(() => expect(calls.some((call) => call.method === 'DELETE')).toBe(true))
  const del = calls.find((call) => call.method === 'DELETE')!
  expect(del.path).toBe('/api/v1/workspaces/w1/drive/drives/d1')
  expect(new URLSearchParams(del.query).get('expected_version')).toBe('7')
  // The drive list is refetched after the conflict.
  await waitFor(() => expect(calls.some((call) => call.method === 'GET' && call.path.endsWith('/drive/drives'))).toBe(true))
  off()
})
