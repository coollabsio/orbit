import { afterEach, expect, test } from 'bun:test'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, renderHook, waitFor } from '@testing-library/react'
import type { ReactNode } from 'react'
import { queryKeys } from '@/api/queryKeys'
import { useChildren, useCreateFolder, useStar } from './items'

const originalFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = originalFetch
})

type Call = { method: string; path: string; search: string; body: unknown }

function mockFetch(handler: (call: Call) => Response) {
  const calls: Call[] = []
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const request = input as Request
    const text = await request.text()
    const url = new URL(request.url)
    const call = { method: request.method, path: url.pathname, search: url.search, body: text ? JSON.parse(text) : undefined }
    calls.push(call)
    return handler(call)
  }) as unknown as typeof fetch
  return calls
}

function setup() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })
  const wrapper = ({ children }: { children: ReactNode }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>
  return { client, wrapper }
}

const item = (id: string) => ({
  id, drive_id: 'd1', parent_id: null, kind: 'file', name: id, media_type: null, byte_size: 1, status: 'ready', version: 1,
  created_at: '', updated_at: '', created_by: 'u', updated_by: 'u', trashed_at: null, role: 'owner',
})

test('useChildren fetches with sort and cursor', async () => {
  const { wrapper } = setup()
  const calls = mockFetch((call) =>
    Response.json(call.search.includes('cursor=c1') ? { items: [item('b')], next_cursor: null } : { items: [item('a')], next_cursor: 'c1' }),
  )
  const { result } = renderHook(() => useChildren('w1', 'd1', 'p1', { sort: 'size', desc: true }), { wrapper })
  await waitFor(() => expect(result.current.data?.pages.length).toBe(1))
  expect(calls[0]!.path).toBe('/api/v1/workspaces/w1/drive/drives/d1/items')
  expect(calls[0]!.search).toContain('parent_id=p1')
  expect(calls[0]!.search).toContain('sort=size')
  expect(calls[0]!.search).toContain('desc=true')
  expect(result.current.hasNextPage).toBe(true)
  await act(async () => {
    await result.current.fetchNextPage()
  })
  await waitFor(() => expect(result.current.data?.pages.length).toBe(2))
  expect(calls[1]!.search).toContain('cursor=c1')
  expect(result.current.hasNextPage).toBe(false)
})

test('a mutation invalidates the drive subtree only', async () => {
  const { client, wrapper } = setup()
  client.setQueryData(queryKeys.drive.drives('w1'), { items: [] })
  client.setQueryData(queryKeys.tasks.all('w1'), 'tasks')
  mockFetch(() => Response.json(item('f'), { status: 201 }))
  const { result } = renderHook(() => useCreateFolder('w1'), { wrapper })
  await act(async () => {
    await result.current.mutateAsync({ drive_id: 'd1', name: 'F' })
  })
  expect(client.getQueryState(queryKeys.drive.drives('w1'))?.isInvalidated).toBe(true)
  expect(client.getQueryState(queryKeys.tasks.all('w1'))?.isInvalidated).toBe(false)
})

test('star and unstar use PUT and DELETE', async () => {
  const { wrapper } = setup()
  const calls = mockFetch(() => new Response(null, { status: 204 }))
  const { result } = renderHook(() => useStar('w1'), { wrapper })
  await act(async () => {
    await result.current.mutateAsync({ itemId: 'i1', starred: true })
    await result.current.mutateAsync({ itemId: 'i1', starred: false })
  })
  expect(calls.map((c) => c.method)).toEqual(['PUT', 'DELETE'])
  expect(calls[0]!.path).toBe('/api/v1/workspaces/w1/drive/items/i1/star')
})
