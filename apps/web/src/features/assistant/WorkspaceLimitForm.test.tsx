import { afterEach, expect, test } from 'bun:test'
import { render } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { stubFetch, Wrapper } from './testing'
import { WorkspaceLimitForm } from './WorkspaceLimitForm'

const originalFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = originalFetch
  document.body.innerHTML = ''
})

test('the field follows the workspace it saves for, and a new saved value it was not edited from', async () => {
  stubFetch()
  const field = () => view.getByPlaceholderText('Instance limit') as HTMLInputElement
  const view = render(<Wrapper><WorkspaceLimitForm workspaceId="ws-a" saved={50} /></Wrapper>)
  expect(field().value).toBe('50')
  await userEvent.clear(field())
  await userEvent.type(field(), '70')

  // another workspace: its own limit, not the draft typed for the first
  view.rerender(<Wrapper><WorkspaceLimitForm workspaceId="ws-b" saved={null} /></Wrapper>)
  expect(field().value).toBe('')

  // a refreshed saved value shows when the field was not edited from the old one
  view.rerender(<Wrapper><WorkspaceLimitForm workspaceId="ws-b" saved={20} /></Wrapper>)
  expect(field().value).toBe('20')
})
