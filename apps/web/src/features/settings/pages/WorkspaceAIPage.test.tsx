import { afterEach, expect, test } from 'bun:test'
import { renderHook, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { ReactNode } from 'react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { WorkspaceRole } from '@orbit/api/generated/types.gen'
import { WorkspaceContext } from '@/features/workspaces/workspaceContext'
import { useSettingsArea } from '@/features/settings/settingsNav'
import { renderWithWorkspace } from '@/test/renderWithWorkspace'
import { testWorkspace } from '@/test/workspace'
import { WorkspaceAIPage } from './WorkspaceAIPage'

const originalFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = originalFetch
  document.body.innerHTML = ''
})

const base = { enabled: true, use_instance: true, instance_configured: true, provider: '', base_url: '', model: '', has_key: false, key_hint: '', capabilities: { tools: false, images: false, pdfs: false } }

const member = (user_id: string, display_name: string, runs: number, input_tokens = 0, output_tokens = 0) => ({ user_id, display_name, runs, input_tokens, output_tokens })
const noUsage = { month_start: Date.UTC(2026, 11, 1), resets_at: Date.UTC(2027, 0, 1), runs: 0, user_limit: null, workspace_limit: null, override: null, can_override: false, members: [] }

function stub(settings = base, usage: Record<string, unknown> = noUsage) {
  const puts: unknown[] = []
  let current = settings
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const request = input as Request
    const url = new URL(request.url)
    if (url.pathname.endsWith('/assistant/usage')) return Response.json(usage)
    if (url.pathname.includes('/admin/assistant/workspaces/')) {
      const body = await request.json()
      puts.push({ limit: body })
      return Response.json(body)
    }
    if (url.pathname.endsWith('/assistant/settings')) {
      if (request.method === 'PUT') {
        const body = (await request.json()) as { enabled: boolean; override: { provider: string } | null }
        puts.push(body)
        current = { ...current, enabled: body.enabled, use_instance: body.override === null }
      }
      return Response.json(current)
    }
    return Response.json({ items: [], next_cursor: null })
  }) as unknown as typeof fetch
  return puts
}

test('Enabled turns the assistant off and keeps the instance model', async () => {
  const puts = stub()
  const view = renderWithWorkspace(<WorkspaceAIPage />)
  await userEvent.click(await view.findByRole('switch', { name: 'Enabled' }))
  await waitFor(() => expect(puts).toEqual([{ enabled: false, override: null }]))
})

test('Use the instance model off shows the workspace model form; on again saves it', async () => {
  const puts = stub()
  const view = renderWithWorkspace(<WorkspaceAIPage />)
  const instance = await view.findByRole('switch', { name: 'Use the instance model' })
  expect(view.queryByRole('button', { name: 'Save model' })).toBeNull()
  await userEvent.click(instance)
  expect(view.getByRole('button', { name: 'Save model' })).toBeTruthy()
  expect(puts).toEqual([])
  await userEvent.click(instance)
  await waitFor(() => expect(puts).toEqual([{ enabled: true, override: null }]))
  await waitFor(() => expect(view.queryByRole('button', { name: 'Save model' })).toBeNull())
})

test('members who are not owners or admins have no AI page in the menu, and the page loads nothing', async () => {
  stub()
  const hasAIPage = (role: WorkspaceRole) => {
    const workspace = testWorkspace(role)
    const client = new QueryClient()
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={{ workspace, workspaces: [workspace], selectWorkspace: () => {} }}>{children}</WorkspaceContext.Provider>
      </QueryClientProvider>
    )
    return renderHook(() => useSettingsArea('settings'), { wrapper }).result.current.sections.flatMap((s) => s.items).some((item) => item.to === '/settings/ai')
  }
  expect(hasAIPage('member')).toBe(false)
  expect(hasAIPage('owner')).toBe(true)

  const puts = stub()
  const requests: string[] = []
  const inner = globalThis.fetch
  globalThis.fetch = ((input: RequestInfo | URL) => {
    requests.push((input as Request).url)
    return inner(input)
  }) as typeof fetch
  const view = renderWithWorkspace(<WorkspaceAIPage />, { role: 'member' })
  expect(view.getByText('Only workspace owners and admins can change the AI settings.')).toBeTruthy()
  expect(requests.filter((url) => url.includes('/assistant/settings'))).toEqual([])
  expect(puts).toEqual([])
})

test('Usage this month lists each member\'s messages and tokens, with the monthly limits', async () => {
  stub(base, { ...noUsage, runs: 3, user_limit: 100, workspace_limit: 500, members: [member('u1', 'Ada Lovelace', 2, 1200, 300), member('u2', 'Bob Kahn', 1)] })
  const view = renderWithWorkspace(<WorkspaceAIPage />)
  expect(await view.findByText('Ada Lovelace')).toBeTruthy()
  expect(view.getByText('3 messages')).toBeTruthy()
  expect(view.getByText('2 messages, 1.5K tokens')).toBeTruthy()
  expect(view.getByText('1 message, 0 tokens')).toBeTruthy()
  expect(view.getByText('Limits on the instance model: 100 messages per member and 500 for the workspace each month.')).toBeTruthy()
  expect(view.queryByRole('textbox', { name: 'Monthly limit for this workspace' })).toBeNull()
})

test('an installation admin sets and clears this workspace\'s monthly limit', async () => {
  const puts = stub(base, { ...noUsage, workspace_limit: 500, can_override: true })
  const view = renderWithWorkspace(<WorkspaceAIPage />)
  const field = await view.findByRole('textbox', { name: 'Monthly limit for this workspace' })
  await userEvent.type(field, '800')
  await userEvent.click(view.getByRole('button', { name: 'Save limit' }))
  await waitFor(() => expect(puts).toEqual([{ limit: { runs_per_month_override: 800 } }]))
  await userEvent.clear(field)
  await userEvent.click(view.getByRole('button', { name: 'Save limit' }))
  await waitFor(() => expect(puts).toEqual([{ limit: { runs_per_month_override: 800 } }, { limit: { runs_per_month_override: null } }]))
})
