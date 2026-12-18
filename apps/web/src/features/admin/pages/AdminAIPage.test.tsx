import { afterEach, expect, test } from 'bun:test'
import { waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { renderWithWorkspace } from '@/test/renderWithWorkspace'
import { AdminAIPage } from './AdminAIPage'

const originalFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = originalFetch
  document.body.innerHTML = ''
})

const saved = {
  provider: 'anthropic', base_url: '', model: 'claude-sonnet-5-5', has_key: true, key_hint: '…wxyz',
  capabilities: { tools: true, images: true, pdfs: false }, step_cap: 25, upload_limit_bytes: 20971520, user_runs_per_month: null, workspace_runs_per_month: null,
}

const problem = (status: number, code: string, detail: string) =>
  Response.json({ type: 'about:blank', title: 'Refused', status, detail, code, instance: '/', request_id: 'r1' }, { status, headers: { 'content-type': 'application/problem+json' } })

function stub(test: () => Response) {
  const bodies: unknown[] = []
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const request = input as Request
    const url = new URL(request.url)
    if (url.pathname === '/api/v1/admin/assistant/test') {
      bodies.push(await request.json())
      return test()
    }
    if (url.pathname === '/api/v1/admin/assistant') return Response.json(saved)
    return Response.json({ items: [], next_cursor: null })
  }) as unknown as typeof fetch
  return bodies
}

test('the key field shows the saved key as a hint and stays empty', async () => {
  stub(() => Response.json({ tools: true, images: false, pdfs: false }))
  const view = renderWithWorkspace(<AdminAIPage />)
  const key = (await view.findByLabelText(/^API key/)) as HTMLInputElement
  expect(key.value).toBe('')
  expect(key.placeholder).toBe('Saved key …wxyz. Leave empty to keep it.')
  expect((view.getByLabelText(/^Model/) as HTMLInputElement).value).toBe('claude-sonnet-5-5')
})

test('Test connection says what the model can do, and sends no key when the field is empty', async () => {
  const bodies = stub(() => Response.json({ tools: true, images: true, pdfs: false }))
  const view = renderWithWorkspace(<AdminAIPage />)
  await userEvent.click(await view.findByRole('button', { name: 'Test connection' }))
  await waitFor(() => expect(view.getByRole('status').textContent).toBe('Connected — tools supported, reads images'))
  expect(bodies[0]).toEqual({ provider: 'anthropic', base_url: '', model: 'claude-sonnet-5-5' })
})

test('a refused test shows the server message', async () => {
  stub(() => problem(422, 'assistant_key_refused', 'The provider refused the key. Check it and try again.'))
  const view = renderWithWorkspace(<AdminAIPage />)
  await userEvent.type(await view.findByLabelText(/^API key/), 'sk-new')
  await userEvent.click(view.getByRole('button', { name: 'Test connection' }))
  await waitFor(() => expect(view.getByRole('status').textContent).toBe('The provider refused the key. Check it and try again.'))
})

test('Limits saves the monthly message limits; an empty field means no limit', async () => {
  const puts: unknown[] = []
  stub(() => Response.json({ tools: true, images: false, pdfs: false }))
  const inner = globalThis.fetch
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const request = input as Request
    if (request.method === 'PUT' && new URL(request.url).pathname === '/api/v1/admin/assistant') {
      puts.push(await request.json())
      return Response.json(saved)
    }
    return inner(input)
  }) as typeof fetch
  const view = renderWithWorkspace(<AdminAIPage />)
  await userEvent.type(await view.findByLabelText(/^Messages per member each month/), '100')
  await userEvent.click(view.getByRole('button', { name: 'Save limits' }))
  await waitFor(() => expect(puts).toEqual([{ provider: 'anthropic', base_url: '', model: 'claude-sonnet-5-5', step_cap: 25, upload_limit_bytes: 20971520, user_runs_per_month: 100, workspace_runs_per_month: null }]))
})

test('Limits saves the largest file members may attach, in MB', async () => {
  const puts: unknown[] = []
  stub(() => Response.json({ tools: true, images: false, pdfs: false }))
  const inner = globalThis.fetch
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const request = input as Request
    if (request.method === 'PUT' && new URL(request.url).pathname === '/api/v1/admin/assistant') {
      puts.push(await request.json())
      return Response.json(saved)
    }
    return inner(input)
  }) as typeof fetch
  const view = renderWithWorkspace(<AdminAIPage />)
  const field = await view.findByLabelText(/^Largest file/)
  expect((field as HTMLInputElement).value).toBe('20')
  // uploads are held in memory while the server checks them, so the server refuses more than 25 MB
  expect((field as HTMLInputElement).max).toBe('25')
  await userEvent.clear(field)
  await userEvent.type(field, '5')
  await userEvent.click(view.getByRole('button', { name: 'Save limits' }))
  await waitFor(() => expect(puts).toMatchObject([{ upload_limit_bytes: 5 * 1024 * 1024 }]))
})

test('Workspaces lists each workspace with its messages this month and sets its own limit', async () => {
  const puts: { path: string; body: unknown }[] = []
  stub(() => Response.json({ tools: true, images: false, pdfs: false }))
  const inner = globalThis.fetch
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const request = input as Request
    const path = new URL(request.url).pathname
    if (request.method === 'GET' && path === '/api/v1/admin/assistant/workspaces') {
      return Response.json({ items: [
        { workspace_id: 'ws-1', workspace_name: 'Acme', used: 3, runs_per_month_override: null },
        { workspace_id: 'ws-2', workspace_name: 'Globex', used: 0, runs_per_month_override: 40 },
      ] })
    }
    if (request.method === 'PUT' && path.startsWith('/api/v1/admin/assistant/workspaces/')) {
      const body = await request.json()
      puts.push({ path, body })
      return Response.json(body)
    }
    return inner(input)
  }) as typeof fetch
  const view = renderWithWorkspace(<AdminAIPage />)
  const acme = await view.findByRole('listitem', { name: 'Acme' })
  expect(acme.textContent).toContain('3 messages this month')
  expect(view.getByRole('listitem', { name: 'Globex' }).textContent).toContain('Limit 40')
  await userEvent.click(view.getByRole('button', { name: 'Set limit for Acme' }))
  await userEvent.type(view.getByLabelText(/^Monthly limit for Acme/), '20')
  await userEvent.click(view.getByRole('button', { name: 'Save limit' }))
  await waitFor(() => expect(puts).toEqual([{ path: '/api/v1/admin/assistant/workspaces/ws-1', body: { runs_per_month_override: 20 } }]))
})
