import { expect, test } from 'bun:test'
import { selectConversation, selectedConversation } from './store'

test('each workspace keeps its own open conversation', () => {
  selectConversation('w1', 'a1')
  selectConversation('w2', 'b1')
  expect(selectedConversation('w1')).toBe('a1')
  expect(selectedConversation('w2')).toBe('b1')
  selectConversation('w1', null)
  expect(selectedConversation('w1')).toBeNull()
  expect(selectedConversation('w3')).toBeNull()
})
