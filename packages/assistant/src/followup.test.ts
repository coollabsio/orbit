import { expect, test } from 'bun:test'
import type { UIMessage } from 'ai'
import { followUp, runError, runTrace, showsRunError } from './parts'

type Part = UIMessage['parts'][number]
const run = (status: string): Part => ({ type: 'data-run', id: 'r1', data: { status, saves: 2 } }) as Part
const message = (...parts: Part[]): UIMessage => ({ id: 'm1', role: 'assistant', parts })

test('a run stopped at the step limit offers to continue', () => {
  const stopped = message({ type: 'text', text: 'Updated 10 tasks.' } as Part, { type: 'data-stopped', data: { steps: 25 } } as Part, run('done'))
  expect(followUp(stopped)).toEqual({ note: 'Stopped after 25 steps.', label: 'Continue', text: 'Continue.' })
})

test('a failed or interrupted run offers a retry', () => {
  expect(followUp(message(run('failed')))).toEqual({ note: null, label: 'Retry', text: 'Try again.' })
  expect(followUp(message(run('interrupted')))).toEqual({ note: null, label: 'Retry', text: 'Try again.' })
})

test('a finished, stopped by the member, waiting or running run offers nothing', () => {
  for (const status of ['done', 'cancelled', 'awaiting_approval', 'awaiting_input', 'running']) {
    expect(followUp(message(run(status)))).toBeNull()
  }
  expect(followUp({ id: 'u1', role: 'user', parts: [] })).toBeNull()
})

test('a failed or interrupted run tells why, also after a reload', () => {
  const failed = message({ type: 'data-run', id: 'r1', data: { status: 'failed', saves: 1, error: 'The AI key was refused.' } } as Part)
  expect(followUp(failed)).toEqual({ note: 'The AI key was refused.', label: 'Retry', text: 'Try again.' })
  expect(runError(failed)).toBe('The AI key was refused.')
  expect(runError(message(run('failed')))).toBeNull()
})

test('the answer that shows its failure stands in for the chat error', () => {
  const failed = message({ type: 'data-run', id: 'r1', data: { status: 'failed', saves: 1, error: 'The AI key was refused.' } } as Part)
  expect(showsRunError([failed])).toBe(true)
  expect(showsRunError([message(run('failed'))])).toBe(false)
  // a new message that could not be sent is the last one: its error shows
  expect(showsRunError([failed, { id: 'u2', role: 'user', parts: [{ type: 'text', text: 'Again' }] }])).toBe(false)
})

test('a run the server stopped says why in its trace', () => {
  const expired = message({ type: 'data-run', id: 'r1', data: { status: 'cancelled', saves: 2, error: 'Approval expired' } } as Part)
  expect(runTrace(expired)).toEqual(['Approval expired'])
  expect(runTrace(message(run('cancelled')))).toEqual(['Stopped'])
})
