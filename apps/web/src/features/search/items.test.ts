import { expect, test } from 'bun:test'
import { withoutQuotedReply } from './items'

test('a mail passage leaves out the message it replies to', () => {
  expect(withoutQuotedReply('The data is in q3-final.xlsx. Lee On Thu, 19 Nov 2026, Dana Whitfield wrote: > the draft')).toBe('The data is in q3-final.xlsx. Lee')
  expect(withoutQuotedReply('Sounds good. -----Original Message----- From: Sam')).toBe('Sounds good.')
  // a passage that is all quote, or none, stays as it is
  expect(withoutQuotedReply('On Mon, Sam wrote: hi')).toBe('On Mon, Sam wrote: hi')
  expect(withoutQuotedReply('On second thought, ship it')).toBe('On second thought, ship it')
})
