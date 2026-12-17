import { afterEach, expect, test } from 'bun:test'
import { render } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { UIMessage } from 'ai'
import { MessageList, type MessageActions } from './MessageList'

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
