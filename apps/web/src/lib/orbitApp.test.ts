import { afterEach, expect, test } from 'bun:test'
import { enableAppPush, inOrbitApp, orbitAppInfo, serverLabel } from './orbitApp'

const agent = Object.getOwnPropertyDescriptor(navigator, 'userAgent')

afterEach(() => {
  if (agent) Object.defineProperty(navigator, 'userAgent', agent)
  else Reflect.deleteProperty(navigator, 'userAgent')
  Reflect.deleteProperty(window, 'mygo')
})

function setAgent(value: string) {
  Object.defineProperty(navigator, 'userAgent', { configurable: true, value })
}

test('a browser is not the app', async () => {
  setAgent('Mozilla/5.0 (iPhone) AppleWebKit/605.1.15 Mobile/15E148')
  expect(inOrbitApp()).toBe(false)
  await expect(orbitAppInfo()).rejects.toThrow('Not in the Orbit app')
})

test('another MyGo app is not the app', () => {
  setAgent('Mozilla/5.0 (iPhone) AppleWebKit/605.1.15 JeanMobile/1.0')
  Object.assign(window, { mygo: { call: async () => null } })
  expect(inOrbitApp()).toBe(false)
})

test('the app calls its OrbitApp service', async () => {
  setAgent('Mozilla/5.0 (iPhone) AppleWebKit/605.1.15 Mobile/15E148 OrbitApp/1.0.0')
  const calls: string[] = []
  Object.assign(window, {
    mygo: {
      call: async (method: string) => {
        calls.push(method)
        return method === 'OrbitApp.Info' ? { server: 'https://app.orbit.so', version: '1.0.0', push: '' } : null
      },
    },
  })
  expect(inOrbitApp()).toBe(true)
  expect((await orbitAppInfo()).server).toBe('https://app.orbit.so')
  await enableAppPush()
  expect(calls).toEqual(['OrbitApp.Info', 'OrbitApp.EnablePush'])
})

test('serverLabel', () => {
  expect(serverLabel('https://app.orbit.so')).toBe('app.orbit.so')
  expect(serverLabel('http://10.0.0.2:18080')).toBe('http://10.0.0.2:18080')
})
