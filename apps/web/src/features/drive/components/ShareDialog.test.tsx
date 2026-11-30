import { afterEach, expect, test } from 'bun:test'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, render, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router'
import type { DriveAccessList, DriveItem, WorkspaceRecord } from '@orbit/api/generated/types.gen'
import { queryKeys } from '@/api/queryKeys'
import type { User } from '@/features/workspaces/models'
import { WorkspaceContext } from '@/features/workspaces/workspaceContext'
import { memberRoleOptions, shareRoleOptions } from '../shareLib'
import { ShareDialog } from './ShareDialog'

const originalFetch = globalThis.fetch
afterEach(() => {
  cleanup()
  globalThis.fetch = originalFetch
})

const person = (id: string, name: string, role: User['role'] = 'Member') => ({ id, name, handle: id, role, email: '', color: '#888', title: '', roleIds: [], version: 1, membershipId: id, can: {} }) as unknown as User

const item = (role: string): DriveItem => ({
  id: 'i1', drive_id: 'd1', parent_id: 'f1', kind: 'file', name: 'plan.pdf', media_type: 'application/pdf', byte_size: 10, status: 'ready', version: 1,
  created_at: '', updated_at: '', created_by: 'u1', updated_by: 'u1', trashed_at: null, role,
})

const access: DriveAccessList = {
  shares: [{ item_id: 'i1', user_id: 'u2', role: 'viewer', shared_by: 'u1', created_at: '' }],
  inherited: [{ from_item_id: 'f1', user_id: 'u3', role: 'editor' }],
  drive_members: [{ drive_id: 'd1', user_id: 'u4', role: 'manager', added_by: 'u1', created_at: '' }],
  project: { id: 'p1', name: 'Apollo' },
}

function mount(role: string) {
  globalThis.fetch = (async () => new Response('{}', { status: 500 })) as unknown as typeof fetch
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } })
  const workspace = { id: 'w1' } as WorkspaceRecord
  client.setQueryData(queryKeys.drive.item('w1', 'i1'), { item: item(role), role, starred: false, path: [{ id: 'f1', name: 'Designs' }] })
  client.setQueryData(queryKeys.drive.access('w1', 'i1'), access)
  client.setQueryData(queryKeys.members('w1'), [person('u1', 'Ada'), person('u2', 'Bo'), person('u3', 'Cy'), person('u4', 'Di'), person('u5', 'Ed'), person('g1', 'Guest', 'Guest')])
  return render(
    <QueryClientProvider client={client}>
      <WorkspaceContext value={{ workspace, workspaces: [workspace], selectWorkspace: () => {} }}>
        <MemoryRouter>
          <ShareDialog item={item(role)} onClose={() => {}} />
        </MemoryRouter>
      </WorkspaceContext>
    </QueryClientProvider>,
  )
}

test('share dialog lists inherited access sources', async () => {
  const screen = mount('owner')
  const dialog = await screen.findByRole('dialog')
  const groups = within(dialog).getAllByText(/./, { selector: '[data-slot="access-group"] h4' }).map((node) => node.textContent)
  expect(groups).toEqual(['Shared directly', 'From folder “Designs”', 'Drive members', 'Project “Apollo”'])
  const folder = within(dialog).getByText('From folder “Designs”').closest('[data-slot="access-group"]') as HTMLElement
  expect(within(folder).getByText('Cy')).toBeTruthy()
  expect(within(folder).getByText('Editor')).toBeTruthy()
  const members = within(dialog).getByText('Drive members').closest('[data-slot="access-group"]') as HTMLElement
  expect(within(members).getByText('Di')).toBeTruthy()
  expect(within(members).getByText('Manager')).toBeTruthy()
  // Inherited rows cannot be changed here; the direct one can.
  expect(within(folder).queryByRole('combobox')).toBeNull()
  expect(within(dialog).getByRole('combobox', { name: 'Role of Bo' })).toBeTruthy()
})

test('editor cannot pick manager-only roles', async () => {
  expect(shareRoleOptions('editor')).toEqual(['viewer', 'commenter', 'editor'])
  expect(shareRoleOptions('manager')).not.toContain('manager')
  expect(shareRoleOptions('commenter')).toEqual([])
  expect(memberRoleOptions('editor')).toEqual([])
  expect(memberRoleOptions('manager')).toContain('manager')

  const screen = mount('editor')
  const dialog = await screen.findByRole('dialog')
  const trigger = await within(dialog).findByRole('combobox', { name: 'Role for new people' })
  await userEvent.click(trigger)
  const listbox = (await screen.findAllByRole('listbox')).at(-1)!
  const options = within(listbox).getAllByRole('option').map((option) => option.textContent)
  expect(options).toEqual(['Viewer', 'Commenter', 'Editor'])
  expect(screen.queryByRole('option', { name: 'Manager' })).toBeNull()
})

test('a viewer reads the list and cannot share', async () => {
  const screen = mount('viewer')
  const dialog = await screen.findByRole('dialog')
  await waitFor(() => expect(within(dialog).getByText('Shared directly')).toBeTruthy())
  expect(within(dialog).queryByRole('combobox')).toBeNull()
  expect(within(dialog).queryByRole('button', { name: 'Share' })).toBeNull()
})
