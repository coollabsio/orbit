import { expect, test } from 'bun:test'
import { callSettingsChanges, type CallSettingsForm } from './callSettings'

const saved: CallSettingsForm = {
  enabled: true,
  p2p_limit: 4,
  route: 'p2p',
  max_people: 25,
  turn_mode: 'builtin',
  turn_urls: '',
  turn_secret: '',
  camera_max_kbps: 2500,
  screen_max_height: 1440,
  screen_max_fps: 30,
}

test('only changed fields are sent', () => {
  expect(callSettingsChanges(saved, { ...saved, p2p_limit: 3 }, [])).toEqual({ p2p_limit: 3 })
  expect(callSettingsChanges(saved, saved, [])).toEqual({})
})

test('a field set by the environment is never sent', () => {
  expect(callSettingsChanges(saved, { ...saved, p2p_limit: 3, enabled: false }, ['p2p_limit'])).toEqual({ enabled: false })
})

test('TURN URLs are a comma list, and an empty secret keeps the saved one', () => {
  const form = { ...saved, turn_mode: 'external' as const, turn_urls: ' turn:a.example:3478 , turns:b.example:443,', turn_secret: '' }
  expect(callSettingsChanges(saved, form, [])).toEqual({ turn_mode: 'external', turn_urls: ['turn:a.example:3478', 'turns:b.example:443'] })
  expect(callSettingsChanges(saved, { ...form, turn_secret: 'shh' }, []).turn_secret).toBe('shh')
})

test('the route and the most people in a call', () => {
  expect(callSettingsChanges(saved, { ...saved, route: 'relay', max_people: 50 }, [])).toEqual({ route: 'relay', max_people: 50 })
  expect(callSettingsChanges(saved, { ...saved, route: 'relay' }, ['route'])).toEqual({})
})
