import { describe, expect, test } from 'bun:test'
import { DEFAULT_CALL_PREFS, parseCallPrefs } from './prefs'

describe('parseCallPrefs', () => {
  test('nothing stored, bad JSON or wrong types give the defaults', () => {
    expect(parseCallPrefs(null)).toEqual(DEFAULT_CALL_PREFS)
    expect(parseCallPrefs('{nope')).toEqual(DEFAULT_CALL_PREFS)
    expect(parseCallPrefs('{"noise":"loud","mic":7}')).toEqual(DEFAULT_CALL_PREFS)
  })

  test('keeps a valid noise mode and device ids', () => {
    expect(parseCallPrefs('{"noise":"standard","mic":"m1","camera":"c1","speaker":"s1"}')).toEqual({
      noise: 'standard',
      mic: 'm1',
      camera: 'c1',
      speaker: 's1',
    })
  })

  test('the default noise mode is enhanced (RNNoise)', () => {
    expect(DEFAULT_CALL_PREFS.noise).toBe('enhanced')
  })
})
