import { afterEach, expect, test } from 'bun:test'
import { waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { render } from '@/test/render'
import { ChatPrompts } from './ChatPrompts'
import { stubFetch, Wrapper } from './testing'
import { resetAssistantPanel, useAssistantPanel } from './useAssistantContext'

const originalFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = originalFetch
  resetAssistantPanel()
  document.body.innerHTML = ''
})

const ready = (url: URL) => (url.pathname.endsWith('/assistant/status') ? Response.json({ state: 'ready', can_configure: false }) : undefined)
const base = { conversation_id: 'a1', chat_conversation_id: 'c1', text: '', expires_at: 0, calls: [] }
const held = { ...base, run_id: 'r1', thread_root_id: 'm1', kind: 'held', text: 'You have the **Secret** project.' }
const approval = { ...base, run_id: 'r2', conversation_id: 'a2', thread_root_id: 'm2', kind: 'approval', calls: [{ id: 'k1', tool: 'delete_task', input: { permanent: true } }] }
const question = { ...base, run_id: 'r3', conversation_id: 'a3', thread_root_id: 'm3', kind: 'input', calls: [{ id: 'k2', tool: 'ask_user', input: {} }] }
const prompts = (url: URL) => (url.pathname.endsWith('/assistant/chat/prompts') ? Response.json({ prompts: [held, approval, question] }) : undefined)

function Panel() {
  const { open, conversationId } = useAssistantPanel()
  return <output data-testid="panel">{open ? conversationId : 'closed'}</output>
}

test('a held answer shows only to the asker, who posts it in the thread', async () => {
  const requests = stubFetch(ready, prompts, (url, request) =>
    request.method === 'POST' && url.pathname.endsWith('/runs/r1/reply') ? new Response(null, { status: 204 }) : undefined,
  )
  const user = userEvent.setup()
  const view = render(<Wrapper><ChatPrompts conversationId="c1" threadRootId="m1" /></Wrapper>)
  await view.findByText('Only you can see this answer')
  expect(view.getByText('Secret').tagName).toBe('STRONG')
  expect(view.queryByText('Orbit asks to delete a task')).toBeNull()
  await user.click(view.getByRole('button', { name: 'Post in thread' }))
  await waitFor(() => expect(requests.some((r) => r.method === 'POST' && r.url.endsWith('/runs/r1/reply'))).toBe(true))
  const sent = requests.find((r) => r.url.endsWith('/runs/r1/reply'))!
  expect(await sent.json()).toEqual({ to: 'channel' })
})

test('an approval answers every waiting call of its conversation', async () => {
  const requests = stubFetch(ready, prompts, (url, request) =>
    request.method === 'POST' && url.pathname.endsWith('/conversations/a2/approval') ? Response.json({ run_id: 'r2' }) : undefined,
  )
  const user = userEvent.setup()
  const view = render(<Wrapper><ChatPrompts conversationId="c1" /></Wrapper>)
  await view.findByText('Orbit asks to delete a task')
  expect(view.getByText('Permanent')).toBeTruthy()
  await user.click(view.getByRole('button', { name: 'Deny' }))
  await waitFor(() => expect(requests.some((r) => r.url.endsWith('/conversations/a2/approval'))).toBe(true))
  expect(await requests.find((r) => r.url.endsWith('/conversations/a2/approval'))!.json()).toEqual({ approved: false })
})

test('a question continues in the assistant, on its conversation', async () => {
  stubFetch(ready, prompts)
  const user = userEvent.setup()
  const view = render(<Wrapper><ChatPrompts conversationId="c1" threadRootId="m3" /><Panel /></Wrapper>)
  await view.findByText('Orbit has a question')
  await user.click(view.getByRole('button', { name: 'Continue in assistant' }))
  expect(view.getByTestId('panel').textContent).toBe('a3')
})

test('while Orbit answers, the asker sees it work: how long, and the thread it answers in', async () => {
  const working = { ...base, run_id: 'r4', conversation_id: 'a4', thread_root_id: 'm4', kind: 'working', started_at: Date.now() - 65_000 }
  stubFetch(ready, (url) => (url.pathname.endsWith('/assistant/chat/prompts') ? Response.json({ prompts: [working] }) : undefined))
  const user = userEvent.setup()
  const view = render(<Wrapper><Panel /><ChatPrompts conversationId="c1" /></Wrapper>)
  // the heading is the live region; the clock ticks beside it, out of what a screen reader announces
  const heading = await view.findByText('Orbit is answering in the thread…')
  expect(heading.getAttribute('role')).toBe('status')
  const row = heading.closest('[data-slot="assistant-working"]')!
  expect(row.textContent).toContain('1m 05s')
  expect(view.getByRole('button', { name: 'View thread' })).toBeTruthy()
  await user.click(view.getByRole('button', { name: 'Open in assistant' }))
  expect(view.getByTestId('panel').textContent).toBe('a4')
})

test('an approval of a mail send waits for the draft and shows what goes out', async () => {
  const send = { ...base, run_id: 'r4', conversation_id: 'a4', thread_root_id: 'm4', kind: 'approval', calls: [{ id: 'k3', tool: 'send_mail_draft', input: { draft_id: 'draft-1' } }] }
  const draft = {
    id: 'draft-1', mailbox_id: 'mailbox-1', from_address_id: 'from-1', mode: 'new', thread_id: null, parent_message_id: null,
    to: ['member@orbit.test'], cc: [], bcc: [], subject: 'Offsite', body_html: '<p>Friday</p>', files: [], version: 1, created_at: '', updated_at: '',
  }
  let answer: (response: Response) => void = () => {}
  const requests = stubFetch(ready, (url) => {
    if (url.pathname.endsWith('/assistant/chat/prompts')) return Response.json({ prompts: [send] })
    if (url.pathname.endsWith('/mail/drafts/draft-1')) return new Promise<Response>((resolve) => (answer = resolve))
    if (url.pathname.endsWith('/mail/from-addresses')) return Response.json([])
    return undefined
  })
  const view = render(<Wrapper><ChatPrompts conversationId="c1" threadRootId="m4" /></Wrapper>)
  await view.findByText('Loading the draft…')
  expect((view.getByRole('button', { name: 'Approve' }) as HTMLButtonElement).disabled).toBe(true)
  await waitFor(() => expect(requests.some((request) => request.url.endsWith('/mail/drafts/draft-1'))).toBe(true))
  answer(Response.json(draft))
  expect(await view.findByText('Offsite')).toBeTruthy()
  expect(view.getByText('member@orbit.test')).toBeTruthy()
  await waitFor(() => expect((view.getByRole('button', { name: 'Approve' }) as HTMLButtonElement).disabled).toBe(false))
})
