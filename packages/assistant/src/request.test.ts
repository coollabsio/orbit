import { expect, test } from 'bun:test'
import type { UIMessage } from 'ai'
import { requestMessage } from './parts'

test('a new message goes as it is', () => {
  const message = { id: 'u1', role: 'user', parts: [{ type: 'text', text: 'Hi' }] } as UIMessage
  expect(requestMessage(message)).toBe(message)
})

test('a continuation sends only the answered calls, without their big neighbours', () => {
  const big = 'x'.repeat(2_000_000)
  const message = {
    id: 'a1',
    role: 'assistant',
    parts: [
      { type: 'step-start' },
      { type: 'text', text: big, state: 'done' },
      { type: 'dynamic-tool', toolName: 'list_tasks', toolCallId: 'c1', state: 'output-available', input: {}, output: { items: [big] } },
      { type: 'dynamic-tool', toolName: 'delete_task', toolCallId: 'c2', state: 'approval-responded', input: { task_id: 't1' }, approval: { id: 'ap1', approved: true }, toolMetadata: { renders: '' } },
      { type: 'dynamic-tool', toolName: 'ask_user', toolCallId: 'c3', state: 'output-available', input: { title: 'Q', fields: [] }, output: { project: 'p1' } },
      { type: 'data-run', id: 'r1', data: { status: 'awaiting_approval', saves: 1 } },
    ],
  } as unknown as UIMessage
  const sent = requestMessage(message)
  expect(sent).toEqual({
    id: 'a1',
    role: 'assistant',
    parts: [
      { type: 'dynamic-tool', toolName: 'delete_task', toolCallId: 'c2', state: 'approval-responded', input: { task_id: 't1' }, approval: { id: 'ap1', approved: true } },
      { type: 'dynamic-tool', toolName: 'ask_user', toolCallId: 'c3', state: 'output-available', input: { title: 'Q', fields: [] }, output: { project: 'p1' } },
    ],
  } as unknown as UIMessage)
  expect(JSON.stringify(sent).length).toBeLessThan(1000)
})
