import { expect, test } from 'bun:test'
import type { Conversation } from '../../api/types'
import { conversationTitle, type ChatPeople } from './people'

const me = { id: 'u1', name: 'Ada' }
const people = { members: [], byId: new Map([[me.id, me]]), channels: [], tokens: [] } as unknown as ChatPeople

test('the direct message with Orbit is titled Orbit, not after its only member', () => {
  const orbit = { id: 'd1', kind: 'dm', name: '', memberIds: ['u1'], assistant: true } as unknown as Conversation
  expect(conversationTitle(orbit, people, 'u1')).toBe('Orbit')
  const notes = { ...orbit, assistant: false } as Conversation
  expect(conversationTitle(notes, people, 'u1')).toBe('Ada')
})
