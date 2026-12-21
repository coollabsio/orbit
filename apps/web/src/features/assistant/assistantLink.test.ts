import { expect, test } from 'bun:test'
import { assistantFromSearch } from './assistantLink'

test('a link with ?assistant= names the conversation to open and keeps the rest of the query', () => {
  expect(assistantFromSearch('?assistant=conv-1')).toEqual({ conversationId: 'conv-1', search: '' })
  expect(assistantFromSearch('?tab=all&assistant=conv-1')).toEqual({ conversationId: 'conv-1', search: '?tab=all' })
  expect(assistantFromSearch('?tab=all')).toEqual({ conversationId: null, search: '?tab=all' })
  expect(assistantFromSearch('?assistant=')).toEqual({ conversationId: null, search: '' })
})
