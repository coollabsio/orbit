import { afterEach, expect, mock, test } from 'bun:test'
import { render, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { fieldKinds, type AskUserInput } from '@orbit/assistant'
import { AskUserForm } from './AskUserForm'
import { stubFetch, Wrapper } from './testing'

const originalFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = originalFetch
  document.body.innerHTML = ''
})

const label = (kind: string) => `The ${kind}`
/** A field's control by its label, which may end in "(optional)". */
const named = (kind: string) => new RegExp(`^The ${kind}( \\(optional\\))?$`)
const input: AskUserInput = {
  title: 'A few details',
  message: 'So I can file the task.',
  fields: fieldKinds.map((kind) => ({
    name: kind,
    label: label(kind),
    kind,
    required: kind === 'text' || kind === 'project',
    ...(kind === 'select' || kind === 'multiselect' ? { options: [{ value: 'a', label: 'Alpha' }, { value: 'b', label: 'Beta' }] } : {}),
  })),
}

test('every field kind renders with its label, the entity kinds with Orbit pickers', () => {
  stubFetch()
  const view = render(<Wrapper><AskUserForm input={input} onSubmit={() => {}} /></Wrapper>)
  expect(view.getByRole('form', { name: 'A few details' })).toBeTruthy()
  for (const kind of fieldKinds.filter((k) => k !== 'confirm')) expect(view.getByLabelText(named(kind))).toBeTruthy()
  expect(view.getByLabelText(named('project')).tagName).toBe('BUTTON')
  expect(view.getByRole('checkbox', { name: named('confirm') })).toBeTruthy()
  expect(view.getByLabelText(named('textarea')).tagName).toBe('TEXTAREA')
})

test('a missing required field blocks the answer; a full one sends it with picked ids', async () => {
  stubFetch()
  const onSubmit = mock(() => {})
  const user = userEvent.setup()
  const view = render(<Wrapper><AskUserForm input={input} onSubmit={onSubmit} /></Wrapper>)
  await user.click(view.getByRole('button', { name: 'Send' }))
  expect(view.getByRole('alert').textContent).toBe('The text is required.')
  expect(onSubmit).not.toHaveBeenCalled()

  await user.type(view.getByLabelText(named('text')), 'Login bug')
  await user.click(view.getByLabelText(named('project')))
  await user.click(await view.findByRole('option', { name: /Launch/ }))
  await user.click(view.getByRole('button', { name: 'Send' }))
  await waitFor(() => expect(onSubmit).toHaveBeenCalledWith({ text: 'Login bug', project: 'project-1', confirm: false }))
})

test('an answered form shows the answer and cannot be sent again', () => {
  stubFetch()
  const view = render(<Wrapper><AskUserForm input={input} answered={{ text: 'Login bug', project: 'project-1' }} onSubmit={() => {}} /></Wrapper>)
  expect((view.getByLabelText(named('text')) as HTMLInputElement).value).toBe('Login bug')
  expect(view.getByText('Sent')).toBeTruthy()
  expect(view.queryByRole('button', { name: 'Send' })).toBeNull()
})
