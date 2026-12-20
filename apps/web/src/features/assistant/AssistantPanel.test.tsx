import { afterEach, expect, test } from 'bun:test'
import { waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { render } from '@/test/render'
import { AssistantPanel, useAssistantCommand } from './AssistantPanel'
import { stubFetch, Wrapper } from './testing'
import { openAssistant, resetAssistantPanel } from './useAssistantContext'

const originalFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = originalFetch
  resetAssistantPanel()
  document.body.innerHTML = ''
})

const status = (state: string) => (url: URL) => (url.pathname.endsWith('/assistant/status') ? Response.json({ state, can_configure: true }) : undefined)

function Harness() {
  useAssistantCommand()
  return <AssistantPanel />
}

test('the panel stays hidden while the assistant is not ready, and ⌘J does nothing', async () => {
  const requests = stubFetch(status('not_configured'))
  const user = userEvent.setup()
  const view = render(<Wrapper><Harness /></Wrapper>)
  await waitFor(() => expect(requests.some((r) => r.url.endsWith('/assistant/status'))).toBe(true))
  await user.keyboard('{Control>}j{/Control}')
  openAssistant()
  await new Promise((resolve) => setTimeout(resolve, 20))
  expect(view.queryByRole('complementary', { name: 'Assistant' })).toBeNull()
})

test('⌘J opens and closes the panel at once, with no transition', async () => {
  stubFetch(status('ready'))
  const user = userEvent.setup()
  const view = render(<Wrapper><Harness /></Wrapper>)
  await new Promise((resolve) => setTimeout(resolve, 20))
  await user.keyboard('{Control>}j{/Control}')
  const panel = await view.findByRole('complementary', { name: 'Assistant' })
  expect(panel.className).not.toMatch(/transition|animate|duration/)
  expect(document.activeElement?.getAttribute('aria-label')).toBe('Message the assistant')
  await user.keyboard('{Control>}j{/Control}')
  expect(view.queryByRole('complementary', { name: 'Assistant' })).toBeNull()
})

test('the header links to the member\'s assistant settings, where memories are kept', async () => {
  stubFetch(status('ready'))
  const view = render(<Wrapper><Harness /></Wrapper>)
  await new Promise((resolve) => setTimeout(resolve, 20))
  openAssistant()
  const link = await view.findByRole('link', { name: 'Assistant settings' })
  expect(link.getAttribute('href')).toBe('/profile/assistant')
})

test('from 80 % of the monthly limit the panel says how many messages are used', async () => {
  stubFetch((url) => (url.pathname.endsWith('/assistant/status')
    ? Response.json({ state: 'ready', can_configure: false, quota: { used: 9, limit: 10, scope: 'user', resets_at: Date.UTC(2027, 0, 1) } })
    : undefined))
  const view = render(<Wrapper><Harness /></Wrapper>)
  await new Promise((resolve) => setTimeout(resolve, 20))
  openAssistant()
  expect(await view.findByText('You used 9 of your 10 assistant messages for December. Resets on January 1.')).toBeTruthy()
})

// The preload's Response would carry its own stream class: the body is Bun's, as in a browser.
const sse = (...chunks: object[]) => {
  const text = chunks.map((c) => `data: ${JSON.stringify(c)}\n\n`).join('') + 'data: [DONE]\n\n'
  const body = new ReadableStream<Uint8Array>({
    start(controller) {
      controller.enqueue(new TextEncoder().encode(text))
      controller.close()
    },
  })
  const headers = new Headers({ 'content-type': 'text/event-stream', 'x-vercel-ai-ui-message-stream': 'v1' })
  return { ok: true, status: 200, headers, body } as unknown as Response
}

test('a first message creates the conversation and streams the answer, with the page context', async () => {
  const conversation = { id: 'conv-1', workspace_id: 'workspace-1', user_id: 'user-1', title: '', created_at: 1, updated_at: 1 }
  let sent: { message: { role: string; parts: Array<{ text?: string }> }; context: { route: string } } | null = null
  stubFetch(status('ready'), async (url, request) => {
    if (request.method === 'POST' && url.pathname.endsWith('/assistant/conversations')) return Response.json(conversation, { status: 201 })
    if (request.method === 'POST' && url.pathname.endsWith('/conv-1/messages')) {
      sent = await request.json()
      return sse(
        { type: 'start', messageId: 'message-1' },
        { type: 'data-run', id: 'run-1', data: { status: 'running', saves: 0 } },
        { type: 'text-start', id: 't1' },
        { type: 'text-delta', id: 't1', delta: 'You have 2 tasks due.' },
        { type: 'text-end', id: 't1' },
        { type: 'data-run', id: 'run-1', data: { status: 'done', saves: 1 } },
        { type: 'finish' },
      )
    }
    return undefined
  })
  const user = userEvent.setup()
  openAssistant()
  const view = render(<Wrapper><Harness /></Wrapper>)
  const box = await view.findByRole('textbox', { name: 'Message the assistant' })
  await user.type(box, 'What is due?{Enter}')
  expect(await view.findByText('You have 2 tasks due.')).toBeTruthy()
  expect(view.getByRole('article', { name: 'You' }).textContent).toBe('What is due?')
  expect(sent!.message.role).toBe('user')
  expect(sent!.message.parts[0]?.text).toBe('What is due?')
  expect(sent!.context.route).toBe(window.location.pathname)
})

test('a failed answer says why once, under the answer, with Retry', async () => {
  const conversation = { id: 'conv-1', workspace_id: 'workspace-1', user_id: 'user-1', title: '', created_at: 1, updated_at: 1 }
  stubFetch(status('ready'), async (url, request) => {
    if (request.method === 'POST' && url.pathname.endsWith('/assistant/conversations')) return Response.json(conversation, { status: 201 })
    if (request.method === 'POST' && url.pathname.endsWith('/conv-1/messages')) {
      return sse(
        { type: 'start', messageId: 'message-1' },
        { type: 'data-run', id: 'run-1', data: { status: 'running', saves: 0 } },
        { type: 'data-run', id: 'run-1', data: { status: 'failed', saves: 1, error: 'The AI key was refused.' } },
        { type: 'error', errorText: 'The AI key was refused.' },
        { type: 'finish' },
      )
    }
    return undefined
  })
  const user = userEvent.setup()
  openAssistant()
  const view = render(<Wrapper><Harness /></Wrapper>)
  const box = await view.findByRole('textbox', { name: 'Message the assistant' })
  await user.type(box, 'What is due?{Enter}')
  expect(await view.findByRole('button', { name: 'Retry' })).toBeTruthy()
  await new Promise((resolve) => setTimeout(resolve, 20))
  expect(view.getAllByText('The AI key was refused.')).toHaveLength(1)
})

test('the header shows the name the conversation got while its first answer ran', async () => {
  const conversation = { id: 'conv-1', workspace_id: 'workspace-1', user_id: 'user-1', title: 'New conversation', created_at: 1, updated_at: 1 }
  let answered = false
  stubFetch(status('ready'), async (url, request) => {
    if (request.method === 'POST' && url.pathname.endsWith('/assistant/conversations')) return Response.json(conversation, { status: 201 })
    if (request.method === 'GET' && url.pathname.endsWith('/assistant/conversations')) {
      return Response.json({ conversations: [{ ...conversation, title: answered ? 'Tasks due this week' : conversation.title }] })
    }
    if (request.method === 'POST' && url.pathname.endsWith('/conv-1/messages')) {
      answered = true
      return sse(
        { type: 'start', messageId: 'message-1' },
        { type: 'data-run', id: 'run-1', data: { status: 'running', saves: 0 } },
        { type: 'text-start', id: 't1' },
        { type: 'text-delta', id: 't1', delta: 'You have 2 tasks due.' },
        { type: 'text-end', id: 't1' },
        { type: 'data-run', id: 'run-1', data: { status: 'done', saves: 1 } },
        { type: 'finish' },
      )
    }
    return undefined
  })
  const user = userEvent.setup()
  openAssistant()
  const view = render(<Wrapper><Harness /></Wrapper>)
  const box = await view.findByRole('textbox', { name: 'Message the assistant' })
  await user.type(box, 'What is due?{Enter}')
  expect(await view.findByText('You have 2 tasks due.')).toBeTruthy()
  await waitFor(() => expect(view.getByRole('complementary', { name: 'Assistant' }).querySelector('header')?.textContent).toContain('Tasks due this week'))
})

test('a remembered conversation that is gone (deleted elsewhere) opens a new chat', async () => {
  stubFetch(status('ready'), (url) => (/\/assistant\/conversations\/gone$/.test(url.pathname)
    ? Response.json({ type: 'about:blank', title: 'Not Found', status: 404, detail: 'not found', code: 'not_found' }, { status: 404, headers: { 'Content-Type': 'application/problem+json' } })
    : undefined))
  const view = render(<Wrapper><Harness /></Wrapper>)
  await new Promise((resolve) => setTimeout(resolve, 20))
  openAssistant('gone')
  await view.findByRole('complementary', { name: 'Assistant' })
  await waitFor(() => expect(view.getByRole('textbox', { name: 'Message the assistant' })).toBeTruthy())
  expect(view.queryByRole('alert')).toBeNull()
})
