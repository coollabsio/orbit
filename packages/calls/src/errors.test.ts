import { expect, test } from 'bun:test'
import { errorText } from './errors'

test('the detail of a problem the API threw', () => {
  expect(errorText({ status: 409, detail: 'The call is full.' }, 'The call could not start.')).toBe('The call is full.')
})

test('the message of an Error', () => {
  expect(errorText(new Error('NotAllowedError'), 'x')).toBe('NotAllowedError')
})

test('anything else gives the fallback', () => {
  expect(errorText(null, 'The call could not start.')).toBe('The call could not start.')
  expect(errorText({ detail: '' }, 'fallback')).toBe('fallback')
  expect(errorText(new Error(''), 'fallback')).toBe('fallback')
})
