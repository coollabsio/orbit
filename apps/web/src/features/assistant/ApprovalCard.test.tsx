import { afterEach, expect, mock, test } from 'bun:test'
import { render } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { ApprovalCard } from './ApprovalCard'
import { stubFetch, Wrapper } from './testing'

const originalFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = originalFetch
  document.body.innerHTML = ''
})

const input = { task_id: 'task-1', expected_version: 4, notify: true, note: 'Duplicate of ENG-3' }

test('an approval says what will happen, with the arguments in words and the task by its title', async () => {
  stubFetch()
  const respond = mock(() => {})
  const view = render(
    <Wrapper>
      <ApprovalCard name="delete_task" input={input} state="approval-requested" approval={{ id: 'approval-1' }} addToolApprovalResponse={respond} />
    </Wrapper>,
  )
  expect(view.getByRole('region', { name: 'Delete a task' })).toBeTruthy()
  expect(view.getByText('Notify').nextElementSibling?.textContent).toBe('Yes')
  expect(view.getByText('Note').nextElementSibling?.textContent).toBe('Duplicate of ENG-3')
  expect(view.queryByText(/expected/i)).toBeNull()
  expect(await view.findByText('Fix the login page')).toBeTruthy()
  expect(view.getByText('ENG-12')).toBeTruthy()

  await userEvent.click(view.getByRole('button', { name: 'Approve' }))
  expect(respond).toHaveBeenCalledWith({ id: 'approval-1', approved: true })
})

test('deny answers no, and an answered approval keeps the action name', async () => {
  stubFetch()
  const respond = mock(() => {})
  const view = render(
    <Wrapper>
      <ApprovalCard name="delete_task" input={input} state="approval-requested" approval={{ id: 'approval-1' }} addToolApprovalResponse={respond} />
    </Wrapper>,
  )
  await userEvent.click(view.getByRole('button', { name: 'Deny' }))
  expect(respond).toHaveBeenCalledWith({ id: 'approval-1', approved: false })

  view.rerender(
    <Wrapper>
      <ApprovalCard name="delete_task" input={input} state="approval-responded" approval={{ id: 'approval-1', approved: true }} addToolApprovalResponse={respond} />
    </Wrapper>,
  )
  expect(view.getByText('Approved')).toBeTruthy()
  expect(view.queryByRole('button', { name: 'Approve' })).toBeNull()
})
