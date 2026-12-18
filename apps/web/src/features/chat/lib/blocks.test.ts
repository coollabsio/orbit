import { expect, test } from 'bun:test'
import type { MessageBlock } from '@orbit/api/generated/types.gen'
import { blocksForReader, openAssistantTarget } from './blocks'

const open = { type: 'button' as const, text: { type: 'plain_text' as const, text: 'Open in assistant' }, action_id: 'orbit_open_assistant', value: 'conv-1' }

test('Orbit\'s "Open in assistant" button names the conversation it opens', () => {
  expect(openAssistantTarget(open, true)).toBe('conv-1')
})

test('an integration cannot open the assistant, and other buttons are clicks', () => {
  expect(openAssistantTarget(open, false)).toBeNull()
  expect(openAssistantTarget({ ...open, action_id: 'approve' }, true)).toBeNull()
  expect(openAssistantTarget({ ...open, value: undefined }, true)).toBeNull()
})

test('only the member who asked Orbit gets "Open in assistant"; an actions block left empty goes', () => {
  const text = { type: 'markdown' as const, text: 'Two tasks are due.' }
  const actions = { type: 'actions' as const, elements: [open] }
  const blocks = [text, actions] as MessageBlock[]
  expect(blocksForReader(blocks, true)).toEqual(blocks)
  expect(blocksForReader(blocks, false)).toEqual([text] as MessageBlock[])
  const mixed = [{ type: 'actions' as const, elements: [open, { ...open, action_id: 'approve' }] }] as MessageBlock[]
  expect(blocksForReader(mixed, false)).toEqual([{ type: 'actions', elements: [{ ...open, action_id: 'approve' }] }] as MessageBlock[])
})
