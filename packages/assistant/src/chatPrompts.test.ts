import { expect, test } from 'bun:test'
import { promptHeading, promptsHere, type ChatPrompt } from './chatPrompts'

const prompt = (over: Partial<ChatPrompt>): ChatPrompt => ({
  run_id: 'r1',
  conversation_id: 'a1',
  chat_conversation_id: 'c1',
  thread_root_id: 'm1',
  kind: 'approval',
  calls: [{ id: 'k1', tool: 'delete_task', input: { task_id: 't1' } }],
  text: '',
  expires_at: 1,
  ...over,
})

test('a thread shows its own prompts; the conversation shows them all', () => {
  const prompts = [prompt({ run_id: 'r1', thread_root_id: 'm1' }), prompt({ run_id: 'r2', thread_root_id: 'm2' })]
  expect(promptsHere(prompts, 'm2').map((p) => p.run_id)).toEqual(['r2'])
  expect(promptsHere(prompts, null).map((p) => p.run_id)).toEqual(['r1', 'r2'])
})

test('each kind of prompt says what waits', () => {
  expect(promptHeading(prompt({}))).toBe('Orbit asks to delete a task')
  expect(promptHeading(prompt({ calls: [prompt({}).calls[0], { id: 'k2', tool: 'send_mail', input: {} }] }))).toBe('Orbit asks to make 2 changes')
  expect(promptHeading(prompt({ kind: 'input' }))).toBe('Orbit has a question')
  expect(promptHeading(prompt({ kind: 'held', calls: [] }))).toBe('Only you can see this answer')
})

test('a working prompt says Orbit answers, and where', () => {
  expect(promptHeading(prompt({ kind: 'working', calls: [] }))).toBe('Orbit is answering')
  // seen from the channel, the answer comes in a thread
  expect(promptHeading(prompt({ kind: 'working', calls: [] }), { inChannel: true })).toBe('Orbit is answering in the thread')
  expect(promptHeading(prompt({ kind: 'working', calls: [], thread_root_id: null }), { inChannel: true })).toBe('Orbit is answering')
})
