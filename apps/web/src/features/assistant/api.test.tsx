import { afterEach, expect, test } from 'bun:test'
import { render, waitFor } from '@testing-library/react'
import { QueryClient } from '@tanstack/react-query'
import { queryKeys } from '@/api/queryKeys'
import { useUndoCall } from './api'
import { stubFetch, Wrapper } from './testing'

const originalFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = originalFetch
  document.body.innerHTML = ''
})

// After an undo the stored conversation (its receipt now says Undone) and the task or doc it changed are stale.
test('an undo refreshes the conversation and the workspace data it changed', async () => {
  const requests = stubFetch((url, request) => (request.method === 'POST' && url.pathname.endsWith('/undo') ? new Response(null, { status: 204 }) : undefined))
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const conversation = queryKeys.assistant.conversation('workspace-1', 'c1')
  const tasks = queryKeys.tasks.all('workspace-1')
  client.setQueryData(conversation, { id: 'c1' })
  client.setQueryData(tasks, [])
  let undo: ReturnType<typeof useUndoCall> | undefined
  function Probe() {
    undo = useUndoCall('workspace-1')
    return null
  }
  render(<Wrapper client={client}><Probe /></Wrapper>)
  await undo!('run-1', 'call-1')
  expect(requests.some((r) => r.method === 'POST' && new URL(r.url).pathname === '/api/v1/workspaces/workspace-1/assistant/runs/run-1/calls/call-1/undo')).toBe(true)
  await waitFor(() => {
    expect(client.getQueryState(conversation)?.isInvalidated).toBe(true)
    expect(client.getQueryState(tasks)?.isInvalidated).toBe(true)
  })
})
