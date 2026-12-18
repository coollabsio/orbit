import { expect, test } from 'bun:test'
import { openAssistantTarget } from './blocks'

const open = { type: 'button' as const, text: { type: 'plain_text' as const, text: 'Open in assistant' }, action_id: 'orbit_open_assistant', value: 'conv-1' }

test('Orbit\'s "Open in assistant" button names the conversation it opens', () => {
  expect(openAssistantTarget(open, true)).toBe('conv-1')
})

test('an integration cannot open the assistant, and other buttons are clicks', () => {
  expect(openAssistantTarget(open, false)).toBeNull()
  expect(openAssistantTarget({ ...open, action_id: 'approve' }, true)).toBeNull()
  expect(openAssistantTarget({ ...open, value: undefined }, true)).toBeNull()
})
