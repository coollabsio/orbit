import { expect, test } from 'bun:test'
import { limitsText, messageCount, quotaNotice, usageLine } from './quota'

const january = Date.UTC(2027, 0, 1)

test('no notice below 80 % of the limit, or without a limit', () => {
  expect(quotaNotice(null)).toBeNull()
  expect(quotaNotice({ used: 79, limit: 100, scope: 'user', resets_at: january })).toBeNull()
})

test('from 80 % the notice says how many messages are used, and when they reset', () => {
  expect(quotaNotice({ used: 82, limit: 100, scope: 'user', resets_at: january })).toBe('You used 82 of your 100 assistant messages for December. Resets on January 1.')
  expect(quotaNotice({ used: 410, limit: 500, scope: 'workspace', resets_at: january })).toBe('This workspace used 410 of its 500 assistant messages for December. Resets on January 1.')
})

test('at the limit it says what the server says when it refuses', () => {
  expect(quotaNotice({ used: 500, limit: 500, scope: 'workspace', resets_at: january })).toBe('This workspace used its 500 assistant messages for December. Resets on January 1.')
  expect(quotaNotice({ used: 1, limit: 1, scope: 'user', resets_at: Date.UTC(2026, 11, 1) })).toBe('You used your 1 assistant message for November. Resets on December 1.')
})

test('a limit of 0 says there are no messages this month', () => {
  expect(quotaNotice({ used: 0, limit: 0, scope: 'user', resets_at: january })).toBe('You have no assistant messages for December. Resets on January 1.')
  expect(quotaNotice({ used: 3, limit: 0, scope: 'workspace', resets_at: january })).toBe('This workspace has no assistant messages for December. Resets on January 1.')
})

test('a member\'s usage reads as messages and tokens', () => {
  expect(usageLine(2, 1200 + 300)).toBe('2 messages, 1.5K tokens')
  expect(usageLine(1, 0)).toBe('1 message, 0 tokens')
  expect(messageCount(0)).toBe('0 messages')
})

test('the monthly limits read as one sentence', () => {
  expect(limitsText(100, 500)).toBe('Limits on the instance model: 100 messages per member and 500 for the workspace each month.')
  expect(limitsText(1, null)).toBe('Limits on the instance model: 1 message per member each month.')
  expect(limitsText(null, 500)).toBe('Limits on the instance model: 500 messages for the workspace each month.')
  expect(limitsText(null, null)).toBe('No monthly limits.')
})
