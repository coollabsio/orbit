import { afterEach, expect, mock, test } from 'bun:test'
import { render, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient } from '@tanstack/react-query'
import { mailKeys } from '@/features/mail/api/keys'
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

test('a mail send shows the draft it sends: recipients, subject and text', async () => {
  const draft = {
    id: 'draft-1', mailbox_id: 'mailbox-1', from_address_id: 'from-1', mode: 'new', thread_id: null, parent_message_id: null,
    to: ['member@orbit.test'], cc: ['lead@orbit.test'], bcc: [], subject: 'Offsite', body_html: '<p>The team offsite moves to <b>Friday</b>.</p>',
    files: [], version: 1, created_at: '', updated_at: '',
  }
  const from = { address_id: 'from-1', address: 'dev@orbit.test', display_name: 'Orbit Developer', mailbox_id: 'mailbox-1', ready: true }
  stubFetch((url) => {
    if (url.pathname.endsWith('/mail/drafts/draft-1')) return Response.json(draft)
    if (url.pathname.endsWith('/mail/from-addresses')) return Response.json([from])
    return undefined
  })
  const view = render(
    <Wrapper>
      <ApprovalCard name="send_mail_draft" input={{ draft_id: 'draft-1' }} state="approval-requested" approval={{ id: 'approval-1' }} addToolApprovalResponse={mock(() => {})} />
    </Wrapper>,
  )
  expect(await view.findByText('Offsite')).toBeTruthy()
  expect(await view.findByText('Orbit Developer <dev@orbit.test>')).toBeTruthy()
  expect(view.getByText('member@orbit.test')).toBeTruthy()
  expect(view.getByText('lead@orbit.test')).toBeTruthy()
  expect(view.getByText('The team offsite moves to Friday.')).toBeTruthy()
  expect(view.queryByText('draft-1')).toBeNull()
})

test('a mail send can be approved only once the draft it sends is read afresh', async () => {
  const draft = {
    id: 'draft-1', mailbox_id: 'mailbox-1', from_address_id: 'from-1', mode: 'new', thread_id: null, parent_message_id: null,
    to: ['member@orbit.test'], cc: [], bcc: [], subject: 'Offsite v2', body_html: '<p>New text</p>', files: [], version: 2, created_at: '', updated_at: '',
  }
  let answer: (response: Response) => void = () => {}
  const requests = stubFetch((url) => {
    if (url.pathname.endsWith('/mail/drafts/draft-1')) return new Promise<Response>((resolve) => (answer = resolve))
    if (url.pathname.endsWith('/mail/from-addresses')) return Response.json([])
    return undefined
  })
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  // the editor read the draft before: an old copy in the cache is no preview
  client.setQueryData(mailKeys.draft('workspace-1', 'draft-1'), { ...draft, subject: 'Offsite v1', version: 1 })
  const view = render(
    <Wrapper client={client}>
      <ApprovalCard name="send_mail_draft" input={{ draft_id: 'draft-1' }} state="approval-requested" approval={{ id: 'approval-1' }} addToolApprovalResponse={mock(() => {})} />
    </Wrapper>,
  )
  const approve = view.getByRole('button', { name: 'Approve' }) as HTMLButtonElement
  expect(approve.disabled).toBe(true)
  expect(view.queryByText('Offsite v1')).toBeNull()
  await waitFor(() => expect(requests.some((request) => request.url.endsWith('/mail/drafts/draft-1'))).toBe(true))
  answer(Response.json(draft))
  expect(await view.findByText('Offsite v2')).toBeTruthy()
  expect((view.getByRole('button', { name: 'Approve' }) as HTMLButtonElement).disabled).toBe(false)
})
