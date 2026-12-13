import { describe, expect, test } from 'bun:test'
import { callToAnswer, withoutCallLink } from './callLink'

describe('callToAnswer', () => {
  test('an answered ring names its call and conversation', () => {
    expect(callToAnswer('/chat/conv-1', '?call=c1&answer=1')).toEqual({ callId: 'c1', conversationId: 'conv-1' })
    expect(callToAnswer('/w/acme/chat/conv-1', '?answer=1&call=c1')).toEqual({ callId: 'c1', conversationId: 'conv-1' })
  })

  test('a click on a stopped ring, or another page, answers nothing', () => {
    expect(callToAnswer('/chat/conv-1', '?call=c1')).toBeNull()
    expect(callToAnswer('/tasks', '?call=c1&answer=1')).toBeNull()
  })

  test('the answer parameters go and the others stay', () => {
    expect(withoutCallLink('?call=c1&answer=1&thread=t')).toBe('?thread=t')
    expect(withoutCallLink('?call=c1&answer=1')).toBe('')
  })
})
