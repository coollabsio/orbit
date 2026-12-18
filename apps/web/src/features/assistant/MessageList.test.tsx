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

function actions(replies: string[]): MessageActions {
  return { addToolApprovalResponse: async () => undefined, answer: () => undefined, reply: (text) => void replies.push(text) }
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
