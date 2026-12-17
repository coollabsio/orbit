import { afterEach, expect, test } from 'bun:test'
import { render } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { UIMessage } from 'ai'
import { RunTrace } from './RunTrace'

afterEach(() => {
  document.body.innerHTML = ''
})

type Part = UIMessage['parts'][number]
const tool = (id: string, name: string, state: string, extra: Record<string, unknown> = {}) =>
  ({ type: 'dynamic-tool', toolCallId: id, toolName: name, state, input: { id }, output: {}, ...extra }) as Part

test('the trace names the steps of a run and what it waits for, and opens to every call', async () => {
  const message: UIMessage = {
    id: 'm1',
    role: 'assistant',
    parts: [
      { type: 'data-run', id: 'r1', data: { status: 'awaiting_approval', saves: 2 } } as Part,
      tool('c1', 'list_tasks', 'output-available'),
      tool('c2', 'update_task', 'output-available'),
      tool('c3', 'update_task', 'output-available'),
      tool('c4', 'update_task', 'output-available'),
      tool('c5', 'delete_task', 'approval-requested', { approval: { id: 'a1' } }),
    ],
  }
  const view = render(<RunTrace message={message} />)
  const steps = view.getByRole('list', { name: 'What the assistant did' })
  expect([...steps.querySelectorAll('li')].map((li) => li.textContent)).toEqual(['Searched tasks', 'Updated 3 tasks', 'Waiting for approval'])
  expect(steps.lastElementChild?.className).toContain('text-primary')

  await userEvent.click(view.getByRole('button', { expanded: false }))
  expect(view.getAllByRole('button', { name: /Updated a task/ })).toHaveLength(3)
  expect(view.getByRole('button', { name: 'Delete a task…' })).toBeTruthy()
})

test('a finished answer with no calls has no trace', () => {
  const message: UIMessage = { id: 'm1', role: 'assistant', parts: [{ type: 'data-run', id: 'r1', data: { status: 'done', saves: 1 } } as Part, { type: 'text', text: 'Hi' }] }
  const view = render(<RunTrace message={message} />)
  expect(view.container.textContent).toBe('')
})
