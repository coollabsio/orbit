import { afterEach, expect, mock, test } from 'bun:test'
import { render } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { ShowUI } from './ShowUI'
import { stubFetch, Wrapper } from './testing'

const originalFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = originalFetch
  document.body.innerHTML = ''
})

test('a view renders a Card with a live TaskRef', async () => {
  stubFetch()
  const spec = {
    root: 'card',
    elements: {
      card: { type: 'Card', props: { title: 'Due this week' }, children: ['task'] },
      task: { type: 'TaskRef', props: { taskId: 'task-1' } },
    },
  }
  const view = render(<Wrapper><ShowUI spec={spec} onReply={() => {}} /></Wrapper>)
  expect(view.getByText('Due this week')).toBeTruthy()
  expect(await view.findByText('Fix the login page')).toBeTruthy()
})

test('a binding to an action outside the catalog is dropped; the rest of the view stays', async () => {
  stubFetch()
  const onReply = mock(() => {})
  const spec = {
    root: 'card',
    elements: {
      card: { type: 'Card', props: { title: 'Pick one' }, children: ['wipe', 'yes'] },
      wipe: { type: 'Button', props: { label: 'Wipe' }, on: { press: { action: 'delete_everything', params: {} } } },
      yes: { type: 'Button', props: { label: 'This one' }, on: { press: { action: 'reply', params: { text: 'The first' } } } },
    },
  }
  const view = render(<Wrapper><ShowUI spec={spec} onReply={onReply} /></Wrapper>)
  await userEvent.click(view.getByRole('button', { name: 'Wipe' }))
  expect(onReply).not.toHaveBeenCalled()
  await userEvent.click(view.getByRole('button', { name: 'This one' }))
  expect(onReply).toHaveBeenCalledWith('The first', null)
})

test('a spec that is not a view shows a note, not an error', () => {
  const view = render(<Wrapper><ShowUI spec={{ root: 'x', elements: { x: { type: 'Script', props: {} } } }} onReply={() => {}} /></Wrapper>)
  expect(view.getByText('This view can no longer be shown.')).toBeTruthy()
})
