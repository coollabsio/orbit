import { afterEach, expect, test } from 'bun:test'
import { QueryClient } from '@tanstack/react-query'
import { cleanup, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { registerConfirmationHandler } from '@/components/common/confirmAction'
import { queryKeys } from '@/api/queryKeys'
import { renderWithWorkspace } from '@/test/renderWithWorkspace'
import type { User } from '@/features/workspaces/models'
import { AdminDrivesPage } from './AdminDrivesPage'

const originalFetch = globalThis.fetch
afterEach(() => {
  cleanup()
  globalThis.fetch = originalFetch
})

const person = (id: string, name: string) => ({ id, name, handle: id, role: 'Member', email: '', color: '#888', title: '', roleIds: [], version: 1, membershipId: id, can: {} }) as unknown as User

function mount(role: 'owner' | 'member' = 'owner') {
  const calls: { path: string; method: string; body: unknown }[] = []
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const request = new Request(input, init)
    const body = request.method === 'GET' ? null : await request.clone().json().catch(() => null)
    calls.push({ path: new URL(request.url).pathname, method: request.method, body })
    return request.method === 'GET' ? Response.json({ items: [] }) : new Response(null, { status: 204 })
  }) as unknown as typeof fetch
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity }, mutations: { retry: false } } })
  client.setQueryData([...queryKeys.drive.admin('workspace-1'), 'drives'], { items: [{ id: 'sd1', name: 'Design', icon: null, project_id: null, members: 3, byte_size: 2048, version: 1, created_at: '' }] })
  client.setQueryData([...queryKeys.drive.admin('workspace-1'), 'orphans'], { items: [{ drive_id: 'o1', owner_user_id: 'u9', owner_name: 'Former Fran', owner_email: 'fran@example.com', byte_size: 1024, created_at: '' }] })
  client.setQueryData(queryKeys.members('workspace-1'), [person('u1', 'Ada'), person('u2', 'Bo')])
  const view = renderWithWorkspace(<AdminDrivesPage />, { client, role })
  return { view, calls }
}

test('lists shared drives with members and size', async () => {
  const { view } = mount()
  const row = (await view.findByText('Design')).closest('tr')!
  expect(within(row).getByText('3')).toBeTruthy()
  expect(within(row).getByText('2 KB')).toBeTruthy()
})

test('transfer sends the chosen member', async () => {
  const { view, calls } = mount()
  await userEvent.click(await view.findByRole('button', { name: 'Transfer files of Former Fran' }))
  const dialog = await view.findByRole('dialog')
  await userEvent.click(within(dialog).getByText('Bo'))
  await userEvent.click(within(dialog).getByRole('button', { name: 'Transfer' }))
  await waitFor(() => expect(calls.some((call) => call.method === 'POST')).toBe(true))
  const post = calls.find((call) => call.method === 'POST')!
  expect(post.path).toBe('/api/v1/workspaces/workspace-1/drive/admin/orphans/o1/transfer')
  expect(post.body).toEqual({ to: { user_id: 'u2' } })
})

test('delete asks first and then calls the endpoint', async () => {
  let asked = 0
  const off = registerConfirmationHandler(() => {
    asked += 1
    return Promise.resolve(true)
  })
  const { view, calls } = mount()
  await userEvent.click(await view.findByRole('button', { name: 'Delete files of Former Fran' }))
  await waitFor(() => expect(calls.some((call) => call.method === 'DELETE')).toBe(true))
  expect(asked).toBe(1)
  expect(calls.find((call) => call.method === 'DELETE')!.path).toBe('/api/v1/workspaces/workspace-1/drive/admin/orphans/o1')
  off()
})

test('delete does nothing when the confirmation is declined', async () => {
  const off = registerConfirmationHandler(() => Promise.resolve(false))
  const { view, calls } = mount()
  await userEvent.click(await view.findByRole('button', { name: 'Delete files of Former Fran' }))
  await new Promise((resolve) => setTimeout(resolve, 50))
  expect(calls.some((call) => call.method === 'DELETE')).toBe(false)
  off()
})

test('a member sees that only owners and administrators manage drives', async () => {
  const { view, calls } = mount('member')
  await view.findByText('Only workspace owners and administrators can manage drives.')
  expect(calls.length).toBe(0)
})
