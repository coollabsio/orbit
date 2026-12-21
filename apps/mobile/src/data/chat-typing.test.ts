import { expect, test } from 'bun:test'

import { createTypingStore, ORBIT_SENDER_ID, readTypingEvent, typingLabel, typingNames, typingThrottle } from './chat-typing'

const wait = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms))

test('names who types without the reader: Orbit by its name, an unknown id as Someone', () => {
  const names = typingNames(['me', 'ada', ORBIT_SENDER_ID, 'ghost'], 'me', (id) => (id === 'ada' ? 'Ada' : undefined))
  expect(names).toEqual(['Ada', 'Orbit', 'Someone'])
})

test('says one, two, then several typists, and nothing for nobody', () => {
  expect(typingLabel([])).toBe('')
  expect(typingLabel(['Orbit'])).toBe('Orbit is typing')
  expect(typingLabel(['Ada', 'Grace'])).toBe('Ada and Grace are typing')
  expect(typingLabel(['Ada', 'Grace', 'Orbit'])).toBe('Several people are typing')
})

test('a typist shows in their conversation or thread only, and goes when the time is up', async () => {
  const store = createTypingStore(30)
  store.note('c', null, 'ada')
  store.note('c', 'root', 'grace')
  expect(store.get('c', null)).toEqual(['ada'])
  expect(store.get('c', 'root')).toEqual(['grace'])
  expect(store.get('other', null)).toEqual([])
  await wait(60)
  expect(store.get('c', null)).toEqual([])
  expect(store.get('c', 'root')).toEqual([])
})

test('a new signal keeps the typist; their message takes them off at once', async () => {
  const store = createTypingStore(40)
  let changes = 0
  store.subscribe(() => (changes += 1))
  store.note('c', null, 'ada')
  await wait(25)
  store.note('c', null, 'ada')
  await wait(25)
  expect(store.get('c', null)).toEqual(['ada'])
  store.clear('c', null, 'ada')
  expect(store.get('c', null)).toEqual([])
  // a signal from someone already listed changes nothing that is shown
  expect(changes).toBe(2)
})

test('reset forgets everybody', () => {
  const store = createTypingStore(1000)
  store.note('c', null, 'ada')
  store.reset()
  expect(store.get('c', null)).toEqual([])
})

test('the typing signal goes out at most every 8 seconds for each composer, and again at once after a send', () => {
  let now = 0
  const sent: string[] = []
  const throttle = typingThrottle((conversationId, threadRootId) => sent.push(`${conversationId}:${threadRootId ?? ''}`), () => now)
  throttle.typed('c', null)
  now = 3000
  throttle.typed('c', null)
  throttle.typed('c', 'root')
  now = 8000
  throttle.typed('c', null)
  throttle.sent('c', null)
  now = 8500
  throttle.typed('c', null)
  expect(sent).toEqual(['c:', 'c:root', 'c:', 'c:'])
})

test('the live socket adds a typist, and their message or Orbit\'s answer takes them off', () => {
  const store = createTypingStore(1000)
  readTypingEvent(store, { type: 'typing', conversation_id: 'c', thread_root_id: null, user_id: 'ada' }, 'me')
  readTypingEvent(store, { type: 'typing', conversation_id: 'c', thread_root_id: 'root', user_id: ORBIT_SENDER_ID }, 'me')
  // the reader's own signal, from another device, is not shown
  readTypingEvent(store, { type: 'typing', conversation_id: 'c', thread_root_id: null, user_id: 'me' }, 'me')
  readTypingEvent(store, { type: 'typing', conversation_id: 7 }, 'me')
  expect(store.get('c', null)).toEqual(['ada'])
  expect(store.get('c', 'root')).toEqual([ORBIT_SENDER_ID])

  readTypingEvent(store, { type: 'message.created', message: { conversation_id: 'c', thread_root_id: null, author_id: 'ada', bot: null } }, 'me')
  // Orbit's answer is posted as the member who asked
  readTypingEvent(store, { type: 'message.created', message: { conversation_id: 'c', thread_root_id: 'root', author_id: 'me', bot: { kind: 'assistant' } } }, 'me')
  expect(store.get('c', null)).toEqual([])
  expect(store.get('c', 'root')).toEqual([])
})
