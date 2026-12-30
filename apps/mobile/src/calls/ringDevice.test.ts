import { describe, expect, test } from 'bun:test'
import { registerRingDevice, type RingDeviceDeps } from './ringDevice'

function deps(os: string, allowed = true): RingDeviceDeps & { calls: string[] } {
  const calls: string[] = []
  return {
    calls,
    os,
    notificationsAllowed: async () => allowed,
    registerVoip: async (token) => (calls.push(`voip ${token}`), { id: 'voip-1' }),
    registerFcm: async (token) => (calls.push(`fcm ${token}`), { id: 'fcm-1' }),
  }
}

describe('registerRingDevice', () => {
  test('an iPhone registers its VoIP token', async () => {
    const iphone = deps('ios')
    expect(await registerRingDevice(iphone, 'v1')).toBe('voip-1')
    expect(iphone.calls).toEqual(['voip v1'])
  })

  test('an Android phone registers its FCM token for rings only with the notification permission', async () => {
    const allowed = deps('android')
    expect(await registerRingDevice(allowed, 'f1')).toBe('fcm-1')
    expect(allowed.calls).toEqual(['fcm f1'])
    const denied = deps('android', false)
    expect(await registerRingDevice(denied, 'f1')).toBeNull()
    expect(denied.calls).toEqual([])
  })

  test('a server that cannot ring the phone gives null', async () => {
    const failing = { ...deps('android'), registerFcm: async () => Promise.reject(new Error('push_not_configured')) }
    expect(await registerRingDevice(failing, 'f1')).toBeNull()
  })
})
