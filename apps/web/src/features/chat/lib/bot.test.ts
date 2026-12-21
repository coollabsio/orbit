import { expect, test } from 'bun:test'
import { canDeleteMessage } from './bot'

const orbit = { kind: 'assistant' as const, name: 'Orbit', iconUrl: null, iconEmoji: null, interactive: false, webhookId: null }
const hook = { kind: 'webhook' as const, name: 'Deploys', iconUrl: null, iconEmoji: null, interactive: false, webhookId: 'w1' }

test('the author or a moderator deletes a message', () => {
  expect(canDeleteMessage({ authorId: 'me', bot: null }, 'me', { moderator: false, createdChannel: false })).toBe(true)
  expect(canDeleteMessage({ authorId: 'ada', bot: null }, 'me', { moderator: false, createdChannel: false })).toBe(false)
  expect(canDeleteMessage({ authorId: 'ada', bot: null }, 'me', { moderator: true, createdChannel: false })).toBe(true)
})

test("the asker deletes Orbit's answer to them", () => {
  expect(canDeleteMessage({ authorId: 'me', bot: orbit }, 'me', { moderator: false, createdChannel: false })).toBe(true)
  expect(canDeleteMessage({ authorId: 'ada', bot: orbit }, 'me', { moderator: false, createdChannel: true })).toBe(false)
})

test("an integration's message is the channel's: its creator or a moderator deletes it", () => {
  expect(canDeleteMessage({ authorId: 'me', bot: hook }, 'me', { moderator: false, createdChannel: false })).toBe(false)
  expect(canDeleteMessage({ authorId: 'ada', bot: hook }, 'me', { moderator: false, createdChannel: true })).toBe(true)
})
