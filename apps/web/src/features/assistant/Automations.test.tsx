import { afterEach, expect, test } from 'bun:test'
import { waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { AssistantAutomation } from '@orbit/api/generated/types.gen'
import { renderWithWorkspace } from '@/test/renderWithWorkspace'
import { Automations } from './Automations'

const originalFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = originalFetch
  document.body.innerHTML = ''
})

const automation = (over: Partial<AssistantAutomation> = {}): AssistantAutomation => ({
  id: 'a1', name: 'Weekly summary', instruction: 'Summarize my week', schedule: '0 9 * * 1', timezone: 'Europe/Berlin',
  schedule_text: 'Mondays at 9:00 (Berlin time)', enabled: true, next_run_at: Date.UTC(2026, 11, 21, 8, 0), last_run_at: null,
  failures: 0, created_at: 1, updated_at: 1, ...over,
})

/** A server with the member's automations; it records each write as "METHOD path body". */
function stub(initial: AssistantAutomation[]) {
  const writes: string[] = []
  let list = [...initial]
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const request = input as Request
    const path = new URL(request.url).pathname.replace(/^.*\/assistant\/automations/, '')
    const body = request.method === 'GET' || request.method === 'DELETE' ? '' : await request.text()
    if (request.method !== 'GET') writes.push(`${request.method} ${path} ${body}`.trim())
    if (path === '' && request.method === 'POST') {
      const created = automation({ ...(JSON.parse(body) as Partial<AssistantAutomation>), id: 'a2', schedule_text: 'new' })
      list = [...list, created]
      return Response.json(created, { status: 201 })
    }
    if (path === '') return Response.json({ automations: list, limit: 20 })
    if (path.endsWith('/run')) return Response.json({ conversation_id: 'c9' }, { status: 201 })
    const id = path.slice(1)
    list = list.map((a) => (a.id === id ? { ...a, ...(JSON.parse(body) as Partial<AssistantAutomation>) } : a))
    return Response.json(list.find((a) => a.id === id))
  }) as unknown as typeof fetch
  return writes
}

test('an automation shows when it runs, and the switch pauses it', async () => {
  const writes = stub([automation()])
  const view = renderWithWorkspace(<Automations workspaceId="workspace-1" />)
  expect(await view.findByText('Weekly summary')).toBeTruthy()
  expect(view.getByText('Mondays at 9:00 (Berlin time)')).toBeTruthy()
  expect(view.getByText(/^Next run /)).toBeTruthy()
  expect(view.getByText('1 of 20')).toBeTruthy()
  await userEvent.click(view.getByRole('switch', { name: 'Run Weekly summary on its schedule' }))
  await waitFor(() => expect(writes).toEqual(['PATCH /a1 {"enabled":false}']))
})

test('a new automation is made from the picker: weekly on the days chosen, at the time, in a zone', async () => {
  const writes = stub([])
  const view = renderWithWorkspace(<Automations workspaceId="workspace-1" />)
  expect(await view.findByText('No automations yet')).toBeTruthy()
  await userEvent.click(view.getByRole('button', { name: /New automation/ }))
  await userEvent.type(await view.findByLabelText(/^Name/), 'Standup')
  await userEvent.type(view.getByLabelText(/^Instruction/), 'List what is due today')
  await userEvent.click(view.getByRole('button', { name: 'Thu' }))
  await userEvent.click(view.getByRole('button', { name: 'Create automation' }))
  await waitFor(() => expect(writes).toHaveLength(1))
  const body = JSON.parse(writes[0]!.replace(/^POST  /, '')) as Record<string, string>
  expect(body).toMatchObject({ name: 'Standup', instruction: 'List what is due today', schedule: '0 9 * * 1,4' })
  expect(body.timezone).toBeTruthy()
})

test('a weekly schedule with no day says why it cannot be saved', async () => {
  stub([])
  const view = renderWithWorkspace(<Automations workspaceId="workspace-1" />)
  expect(await view.findByText('No automations yet')).toBeTruthy()
  await userEvent.click(view.getByRole('button', { name: /New automation/ }))
  expect(view.queryByText('Choose at least one day.')).toBeNull()
  await userEvent.click(view.getByRole('button', { name: 'Mon' }))
  expect(view.getByText('Choose at least one day.')).toBeTruthy()
  await userEvent.click(view.getByRole('button', { name: 'Cancel' }))
  await waitFor(() => expect(view.queryByRole('dialog')).toBeNull())
})
