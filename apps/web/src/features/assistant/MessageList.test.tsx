import { afterEach, expect, test } from 'bun:test'
import { render } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { UIMessage } from 'ai'
import { MessageList, type MessageActions } from './MessageList'
import { stubFetch, Wrapper } from './testing'

afterEach(() => {
  document.body.innerHTML = ''
})

type Part = UIMessage['parts'][number]
const run = (status: string): Part => ({ type: 'data-run', id: 'r1', data: { status, saves: 2 } }) as Part
const assistant = (id: string, ...parts: Part[]): UIMessage => ({ id, role: 'assistant', parts })
const user = (id: string, text: string): UIMessage => ({ id, role: 'user', parts: [{ type: 'text', text }] })

function actions(replies: string[], undo: MessageActions['undo'] = async () => undefined): MessageActions {
  return { addToolApprovalResponse: async () => undefined, answer: () => undefined, reply: (text) => void replies.push(text), undo }
}

test('a run stopped at the step limit says so, and Continue sends the next message', async () => {
  const replies: string[] = []
  const stopped = assistant('a1', { type: 'text', text: 'Updated 10 tasks.' } as Part, { type: 'data-stopped', data: { steps: 25 } } as Part, run('done'))
  const view = render(<MessageList messages={[user('u1', 'Tidy up'), stopped]} actions={actions(replies)} />)
  expect(view.getByText('Stopped after 25 steps.')).toBeTruthy()
  await userEvent.click(view.getByRole('button', { name: 'Continue' }))
  expect(replies).toEqual(['Continue.'])
})

test('only the last message offers Retry after a failure', () => {
  const view = render(
    <MessageList messages={[user('u1', 'One'), assistant('a1', run('failed')), user('u2', 'Two'), assistant('a2', run('interrupted'))]} actions={actions([])} />,
  )
  expect(view.getAllByRole('button', { name: 'Retry' })).toHaveLength(1)
})

// A form or an approval is answered only while its run waits for it: once the run was stopped, it stays unanswered.
test('a form and an approval of a stopped run cannot be answered', () => {
  const meta = { decision: 'client', group: 'ui', renders: '' }
  const form = {
    type: 'dynamic-tool', toolName: 'ask_user', toolCallId: 'c1', state: 'input-available', toolMetadata: meta,
    input: { title: 'Offsite date', fields: [{ name: 'day', label: 'Offsite day', kind: 'date' }] },
  } as unknown as Part
  const approval = {
    type: 'dynamic-tool', toolName: 'delete_task', toolCallId: 'c2', state: 'approval-requested', approval: { id: 'a1' },
    toolMetadata: { decision: 'approve', group: 'tasks', renders: '' }, input: { task_id: 'task-1' },
  } as unknown as Part
  stubFetch()
  const waiting = render(<Wrapper><MessageList messages={[user('u1', 'Ask me'), assistant('a1', form, approval, run('awaiting_input'))]} actions={actions([])} /></Wrapper>)
  expect(waiting.getByRole('button', { name: 'Send' })).toBeTruthy()
  expect(waiting.getByRole('button', { name: 'Approve' })).toBeTruthy()
  waiting.unmount()

  const stopped = render(<Wrapper><MessageList messages={[user('u1', 'Ask me'), assistant('a1', form, approval, run('cancelled'))]} actions={actions([])} /></Wrapper>)
  expect(stopped.queryByRole('button', { name: 'Send' })).toBeNull()
  expect(stopped.queryByRole('button', { name: 'Approve' })).toBeNull()
  expect(stopped.getAllByText('Not answered')).toHaveLength(2)
})

// A write the server can take back shows Undo on its receipt; once undone, the receipt says so (after a reload too).
test('a receipt offers Undo once, then says Undone', async () => {
  const created = {
    type: 'dynamic-tool', toolName: 'create_task', toolCallId: 'c1', state: 'output-available', input: {},
    output: { id: 'task-1', identifier: 'ENG-1', title: 'Write docs', project_id: 'p1' },
    toolMetadata: { decision: 'receipt', group: 'tasks', renders: 'ChangeReceipt' },
  } as unknown as Part
  const receipt = (data: Record<string, unknown>) => ({ type: 'data-receipt', data: { toolCallId: 'c1', tool: 'create_task', ...data } }) as Part
  const calls: string[] = []
  const view = render(
    <Wrapper>
      <MessageList messages={[user('u1', 'Add it'), assistant('a1', created, receipt({ undo: true }), run('done'))]} actions={actions([], async (run, call) => void calls.push(`${run}/${call}`))} />
    </Wrapper>,
  )
  await userEvent.click(view.getByRole('button', { name: 'Undo' }))
  expect(calls).toEqual(['r1/c1'])
  expect(view.getByText('Undone')).toBeTruthy()
  expect(view.queryByRole('button', { name: 'Undo' })).toBeNull()
  view.unmount()

  const reloaded = render(
    <Wrapper>
      <MessageList messages={[user('u1', 'Add it'), assistant('a1', created, receipt({ undo: true, undone: true }), run('done'))]} actions={actions([])} />
    </Wrapper>,
  )
  expect(reloaded.getByText('Undone')).toBeTruthy()
  expect(reloaded.queryByRole('button', { name: 'Undo' })).toBeNull()
})

test('a failed undo says why and keeps Undo', async () => {
  const created = {
    type: 'dynamic-tool', toolName: 'create_task', toolCallId: 'c1', state: 'output-available', input: {},
    output: { id: 'task-1', identifier: 'ENG-1', title: 'Write docs', project_id: 'p1' },
    toolMetadata: { decision: 'receipt', group: 'tasks', renders: 'ChangeReceipt' },
  } as unknown as Part
  const receipt = { type: 'data-receipt', data: { toolCallId: 'c1', tool: 'create_task', undo: true } } as Part
  const view = render(
    <Wrapper>
      <MessageList
        messages={[user('u1', 'Add it'), assistant('a1', created, receipt, run('done'))]}
        actions={actions([], async () => {
          throw new Error('It changed after the assistant\'s change. Open it to undo by hand.')
        })}
      />
    </Wrapper>,
  )
  await userEvent.click(view.getByRole('button', { name: 'Undo' }))
  expect(view.getByText("It changed after the assistant's change. Open it to undo by hand.")).toBeTruthy()
  expect(view.getByRole('button', { name: 'Undo' })).toBeTruthy()
})

// A memory the assistant saved shows the fact itself, Undo, and a link to the memories page.
test('a memory receipt shows the fact, Undo and where to manage memories', async () => {
  const saved = {
    type: 'dynamic-tool', toolName: 'remember', toolCallId: 'c1', state: 'output-available', input: { content: 'Prefers short answers' },
    output: { id: 'm1', content: 'Prefers short answers', source: 'assistant' },
    toolMetadata: { decision: 'receipt', group: 'memory', renders: 'MemoryReceipt' },
  } as unknown as Part
  const receipt = { type: 'data-receipt', data: { toolCallId: 'c1', tool: 'remember', undo: true } } as Part
  const calls: string[] = []
  const view = render(
    <Wrapper>
      <MessageList messages={[user('u1', 'Remember that'), assistant('a1', saved, receipt, run('done'))]} actions={actions([], async (run, call) => void calls.push(`${run}/${call}`))} />
    </Wrapper>,
  )
  expect(view.getByText('Saved to memory', { selector: 'span' })).toBeTruthy()
  expect(view.getByText('Prefers short answers')).toBeTruthy()
  expect(view.getByRole('link', { name: 'Manage memories' }).getAttribute('href')).toBe('/profile/assistant')
  await userEvent.click(view.getByRole('button', { name: 'Undo' }))
  expect(calls).toEqual(['r1/c1'])
  expect(view.getByText('Undone')).toBeTruthy()
})

// An automation the assistant made says when it runs, in words, and links to where the member manages it.
test('an automation receipt says when it runs and where to manage automations', () => {
  const created = {
    type: 'dynamic-tool', toolName: 'create_automation', toolCallId: 'c1', state: 'output-available',
    input: { name: 'Weekly summary', instruction: 'Summarize my week', schedule: '0 9 * * 1' },
    output: { id: 'a1', name: 'Weekly summary', schedule_text: 'Mondays at 9:00 (Berlin time)', timezone: 'Europe/Berlin', enabled: true,
      next_run_at: Date.UTC(2026, 11, 21, 8, 0) },
    toolMetadata: { decision: 'receipt', group: 'automations', renders: 'AutomationReceipt' },
  } as unknown as Part
  const view = render(
    <Wrapper>
      <MessageList messages={[user('u1', 'Every Monday at 9'), assistant('a1', created, run('done'))]} actions={actions([])} />
    </Wrapper>,
  )
  expect(view.getByText('Weekly summary')).toBeTruthy()
  expect(view.getByText('Mondays at 9:00 (Berlin time)')).toBeTruthy()
  expect(view.getByText(/^Next run /)).toBeTruthy()
  expect(view.getByRole('link', { name: 'Manage automations' }).getAttribute('href')).toBe('/profile/assistant')
})

test('a message with files shows its images and links its other files', () => {
  const message: UIMessage = {
    id: 'u1',
    role: 'user',
    parts: [
      { type: 'file', mediaType: 'image/png', url: '/api/v1/workspaces/w/assistant/files/f1', filename: 'shot.png' },
      { type: 'file', mediaType: 'application/pdf', url: '/api/v1/workspaces/w/assistant/files/f2', filename: 'spec.pdf' },
      { type: 'text', text: 'Compare these' },
    ],
  }
  const view = render(<MessageList messages={[message]} actions={actions([])} />)
  expect(view.getByRole('img', { name: 'shot.png' }).getAttribute('src')).toBe('/api/v1/workspaces/w/assistant/files/f1')
  expect(view.getByRole('link', { name: /spec\.pdf/ }).getAttribute('href')).toBe('/api/v1/workspaces/w/assistant/files/f2')
  expect(view.getByText('Compare these')).toBeTruthy()
})

test('a view the model failed to send leaves no note in the answer; the trace names the failure', () => {
  const broken = {
    type: 'dynamic-tool', toolName: 'show_ui', toolCallId: 'c1', state: 'output-error', input: '{"spec": broken',
    errorText: 'The input is not valid JSON. Call show_ui again with a JSON object that matches its schema.',
  } as unknown as Part
  const view = render(
    <Wrapper>
      <MessageList messages={[user('u1', 'Chart it'), assistant('a1', broken, { type: 'text', text: 'Here it is.' } as Part, run('done'))]} actions={actions([])} />
    </Wrapper>,
  )
  expect(view.queryByText('This view can no longer be shown.')).toBeNull()
  expect(view.getByText('Could not show a view')).toBeTruthy()
})
