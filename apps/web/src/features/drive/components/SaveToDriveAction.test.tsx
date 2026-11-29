import { afterEach, expect, test } from 'bun:test'
import { QueryClient } from '@tanstack/react-query'
import { cleanup, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { Drive } from '@orbit/api/generated/types.gen'
import { queryKeys } from '@/api/queryKeys'
import { renderWithWorkspace } from '@/test/renderWithWorkspace'
import { SaveToDriveAction } from './SaveToDriveAction'

const originalFetch = globalThis.fetch
afterEach(() => {
  cleanup()
  globalThis.fetch = originalFetch
})

const mine = { id: 'dr1', kind: 'personal', name: null, role: 'owner', version: 1 } as Drive

function mount(role: 'owner' | 'guest', onSave: (request: Request) => Response, cached = true) {
  const bodies: unknown[] = []
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const request = new Request(input, init)
    if (request.method === 'POST') {
      bodies.push(await request.clone().json())
      return onSave(request)
    }
    return Response.json({ items: [], next_cursor: null })
  }) as unknown as typeof fetch
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity }, mutations: { retry: false } } })
  if (cached) client.setQueryData(queryKeys.drive.drives('workspace-1'), [mine])
  const view = renderWithWorkspace(<SaveToDriveAction source={{ kind: 'task_attachment', id: 'a1' }} />, { role, client })
  return { view, bodies }
}

test('posts the source and the picked place, then offers to open the file', async () => {
  const { view, bodies } = mount('owner', () => Response.json({ id: 'i9', drive_id: 'dr1', name: 'plan.pdf' }, { status: 201 }))
  await userEvent.click(view.getByRole('button', { name: 'Save to Drive' }))
  await userEvent.click(await view.findByRole('button', { name: 'Save here' }))
  await waitFor(() => expect(bodies.length).toBe(1))
  expect(bodies[0]).toEqual({ drive_id: 'dr1', parent_id: null, source: { kind: 'task_attachment', id: 'a1' } })
  // Toasts of other test files can still be in the page: look in this one.
  const toast = (await view.findByText('Saved to Drive')).closest('[data-sonner-toast]') as HTMLElement
  expect(within(toast).getByRole('button', { name: 'Open' })).toBeTruthy()
})

test('a full storage quota shows "Not enough storage"', async () => {
  const { view } = mount('owner', (request) =>
    Response.json({ type: 'about:blank', title: 'Storage full', status: 413, code: 'storage_quota_exceeded', detail: 'x', request_id: 'r1', instance: new URL(request.url).pathname }, { status: 413, headers: { 'content-type': 'application/problem+json' } }),
  )
  await userEvent.click(view.getByRole('button', { name: 'Save to Drive' }))
  await userEvent.click(await view.findByRole('button', { name: 'Save here' }))
  await view.findByText('Not enough storage')
})

test('a guest does not see the action', () => {
  const { view } = mount('guest', () => Response.json({}))
  expect(view.queryByRole('button', { name: 'Save to Drive' })).toBeNull()
})

test('the button is disabled while the drives are not known', () => {
  const { view } = mount('owner', () => Response.json({}), false)
  expect((view.getByRole('button', { name: 'Save to Drive' }) as HTMLButtonElement).disabled).toBe(true)
})
