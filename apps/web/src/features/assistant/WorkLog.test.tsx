import { afterEach, expect, test } from 'bun:test'
import { render } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { UIMessage } from 'ai'
import { messageLayout } from '@orbit/assistant'
import { MemoryRouter } from 'react-router'
import { WorkLog } from './WorkLog'

afterEach(() => {
  document.body.innerHTML = ''
})

type Part = UIMessage['parts'][number]
const tool = (id: string, name: string, state: string, extra: Record<string, unknown> = {}) =>
  ({ type: 'dynamic-tool', toolCallId: id, toolName: name, state, input: { id }, output: {}, ...extra }) as Part
const message = (...parts: Part[]): UIMessage => ({ id: 'm1', role: 'assistant', parts })
const show = (m: UIMessage) =>
  render(
    <MemoryRouter>
      <WorkLog message={m} layout={messageLayout(m)} />
    </MemoryRouter>,
  )

test('the work says what the run did, and opens to every step and note in order', async () => {
  const m = message(
    { type: 'text', text: 'Let me look.' } as Part,
    tool('c1', 'list_tasks', 'output-available', { output: { items: [] }, toolMetadata: { decision: 'run', renders: 'TaskList' } }),
    tool('c2', 'update_task', 'output-error', { errorText: 'Task not found' }),
    { type: 'text', text: 'Done.' } as Part,
    { type: 'data-run', id: 'r1', data: { status: 'done' } } as Part,
  )
  const view = show(m)
  const header = view.getByRole('button', { expanded: false })
  expect(header.textContent).toBe('Searched tasks and could not update a task1 failed')

  await userEvent.click(header)
  const items = [...view.getByRole('list', { name: 'What the assistant did' }).children].map((li) => li.textContent)
  expect(items).toEqual(['Let me look.', 'Searched tasksNo tasks', 'Could not update a taskTask not found'])

  // a read opens to its card
  await userEvent.click(view.getByRole('button', { name: 'Searched tasks No tasks' }))
  expect(view.getByText('No tasks match.')).toBeTruthy()
})

test('while the run works, the header says the step it is on', () => {
  const m = message(
    tool('c1', 'list_tasks', 'output-available', { output: { items: [] } }),
    tool('c2', 'get_task', 'input-available'),
    { type: 'data-run', id: 'r1', data: { status: 'running' } } as Part,
  )
  const view = show(m)
  const label = view.container.querySelector('[data-work-label]')
  expect(label?.textContent).toBe('Reading a task…')
  expect(label?.className).toContain('assistant-shimmer')
  expect(view.container.textContent).toContain('2 steps')
})

test('a run that waits on the person says so in the accent', () => {
  const m = message(
    tool('c1', 'list_tasks', 'output-available', { output: { items: [] } }),
    tool('c2', 'delete_task', 'approval-requested', { approval: { id: 'a1' } }),
    { type: 'data-run', id: 'r1', data: { status: 'awaiting_approval' } } as Part,
  )
  const label = show(m).container.querySelector('[data-work-label]')
  expect(label?.textContent).toBe('Waiting for your approval')
  expect(label?.className).toContain('text-primary')
})

test('a run that failed before any step shows how it ended, without a chevron that opens nothing', () => {
  const m = message({ type: 'data-run', id: 'r1', data: { status: 'failed', error: 'The AI provider is busy.' } } as Part)
  const view = show(m)
  const header = view.container.querySelector('[data-assistant-work] button') as HTMLButtonElement
  expect(header.textContent).toBe('Failed')
  expect(header.disabled).toBe(true)
  expect(header.querySelector('.assistant-chevron')).toBeNull()
})
