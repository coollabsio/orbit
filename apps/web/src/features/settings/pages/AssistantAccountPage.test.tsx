import { afterEach, expect, test } from 'bun:test'
import { waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { registerConfirmationHandler } from '@/components/common/confirmAction'
import { renderWithWorkspace } from '@/test/renderWithWorkspace'
import { AssistantAccountPage } from './AssistantAccountPage'

const originalFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = originalFetch
  document.body.innerHTML = ''
})

type Memory = { id: string; content: string; source: 'user' | 'assistant'; conversation_id: string | null; created_at: number; updated_at: number; version: number }
const memory = (id: string, content: string, source: Memory['source'] = 'assistant'): Memory => ({
  id, content, source, conversation_id: null, created_at: 1_766_000_000_000, updated_at: 1_766_000_000_000, version: 1_766_000_000_000,
})

/** A server with the member's memories and the memory switch; it records each write as "METHOD path body". */
function stub(initial: Memory[], enabled = true) {
  const writes: string[] = []
  let memories = [...initial]
  let on = enabled
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const request = input as Request
    const path = new URL(request.url).pathname
    const body = request.method === 'GET' || request.method === 'DELETE' ? '' : await request.text()
    if (request.method !== 'GET') writes.push(`${request.method} ${path.replace(/^.*\/assistant/, '')} ${body}`.trim())
    if (path.endsWith('/assistant/automations')) return Response.json({ automations: [], limit: 20 })
    if (path.endsWith('/assistant/preferences')) {
      if (request.method === 'PUT') on = (JSON.parse(body) as { memory_enabled: boolean }).memory_enabled
      return Response.json({ memory_enabled: on })
    }
    if (path.endsWith('/assistant/memories')) {
      if (request.method === 'POST') {
        const saved = memory(`m${memories.length + 1}`, (JSON.parse(body) as { content: string }).content, 'user')
        memories = [...memories, saved]
        return Response.json(saved, { status: 201 })
      }
      if (request.method === 'DELETE') {
        memories = []
        return new Response(null, { status: 204 })
      }
      return Response.json({ memories, limit: 50 })
    }
    const id = path.split('/').at(-1)!
    if (request.method === 'DELETE') {
      memories = memories.filter((m) => m.id !== id)
      return new Response(null, { status: 204 })
    }
    memories = memories.map((m) => (m.id === id ? { ...m, content: (JSON.parse(body) as { content: string }).content } : m))
    return Response.json(memories.find((m) => m.id === id))
  }) as unknown as typeof fetch
  return writes
}

test('the memories list shows who saved each memory and how many there are', async () => {
  stub([memory('m1', 'Prefers due dates on Fridays'), memory('m2', 'Works in Berlin', 'user')])
  const view = renderWithWorkspace(<AssistantAccountPage />)
  expect(await view.findByText('Prefers due dates on Fridays')).toBeTruthy()
  expect(view.getByText('Works in Berlin')).toBeTruthy()
  expect(view.getByText('2 of 50')).toBeTruthy()
  expect(view.getAllByText(/Saved by the assistant/)).toHaveLength(1)
  expect(view.getAllByText(/Written by you/)).toHaveLength(1)
})

test('a memory is added, edited and deleted', async () => {
  const writes = stub([memory('m1', 'Works in Berlin')])
  const view = renderWithWorkspace(<AssistantAccountPage />)
  await view.findByText('Works in Berlin')

  await userEvent.type(view.getByRole('textbox', { name: 'New memory' }), 'Prefers short answers')
  await userEvent.click(view.getByRole('button', { name: 'Add' }))
  expect(await view.findByText('Prefers short answers')).toBeTruthy()

  await userEvent.click(view.getByRole('button', { name: 'Edit memory: Works in Berlin' }))
  const editor = view.getByRole('textbox', { name: 'Memory' })
  await userEvent.clear(editor)
  await userEvent.type(editor, 'Works in Lisbon')
  await userEvent.click(view.getByRole('button', { name: 'Save' }))
  expect(await view.findByText('Works in Lisbon')).toBeTruthy()

  await userEvent.click(view.getByRole('button', { name: 'Delete memory: Works in Lisbon' }))
  await waitFor(() => expect(view.queryByText('Works in Lisbon')).toBeNull())
  expect(writes).toEqual(['POST /memories {"content":"Prefers short answers"}', 'PATCH /memories/m1 {"content":"Works in Lisbon"}', 'DELETE /memories/m1'])
})

test('Clear all asks first, then deletes every memory', async () => {
  const writes = stub([memory('m1', 'Works in Berlin'), memory('m2', 'Prefers Fridays')])
  const unregister = registerConfirmationHandler(async () => true)
  try {
    const view = renderWithWorkspace(<AssistantAccountPage />)
    await view.findByText('Works in Berlin')
    await userEvent.click(view.getByRole('button', { name: 'Clear all' }))
    await waitFor(() => expect(view.queryByText('Works in Berlin')).toBeNull())
    expect(writes).toEqual(['DELETE /memories'])
  } finally {
    unregister()
  }
})

test('the memory switch turns memory off', async () => {
  const writes = stub([memory('m1', 'Works in Berlin')])
  const view = renderWithWorkspace(<AssistantAccountPage />)
  const toggle = await view.findByRole('switch', { name: 'Use memory' })
  await waitFor(() => expect(toggle.getAttribute('aria-checked')).toBe('true'))
  await userEvent.click(toggle)
  await waitFor(() => expect(writes).toEqual(['PUT /preferences {"memory_enabled":false}']))
})
