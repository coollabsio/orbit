import { afterEach, expect, test } from 'bun:test'
import { enableAppPush, inOrbitApp, linkOrigin, openInBrowser, orbitAppInfo, serverIsOlder, serverLabel } from './orbitApp'

const agent = Object.getOwnPropertyDescriptor(navigator, 'userAgent')

afterEach(() => {
  if (agent) Object.defineProperty(navigator, 'userAgent', agent)
  else Reflect.deleteProperty(navigator, 'userAgent')
  Reflect.deleteProperty(window, 'mygo')
  document.querySelector('meta[name="orbit-app-server"]')?.remove()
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
      call: async (method: string, ...args: unknown[]) => {
        calls.push([method, ...args].join(' '))
        return method === 'OrbitApp.Info' ? { server: 'https://app.orbit.so', version: '1.0.0', push: '' } : null
      },
    },
  })
  expect(inOrbitApp()).toBe(true)
  expect((await orbitAppInfo()).server).toBe('https://app.orbit.so')
  await enableAppPush()
  await openInBrowser('https://accounts.example/authorize?x=1')
  expect(calls).toEqual(['OrbitApp.Info', 'OrbitApp.EnablePush', 'OrbitApp.OpenBrowser https://accounts.example/authorize?x=1'])
})

test('serverLabel', () => {
  expect(serverLabel('https://app.orbit.so')).toBe('app.orbit.so')
  expect(serverLabel('http://10.0.0.2:18080')).toBe('http://10.0.0.2:18080')
})

function serverMeta(content: string) {
  const meta = document.createElement('meta')
  meta.name = 'orbit-app-server'
  meta.content = content
  document.head.append(meta)
}

test('copied links use the page origin in a browser, the server in the app', () => {
  serverMeta('https://orbit.example.com/')
  setAgent('Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/605.1.15')
  expect(linkOrigin()).toBe(window.location.origin)

  setAgent('Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/605.1.15 OrbitApp/1.0.0')
  Object.assign(window, { mygo: { call: async () => null } })
  expect(linkOrigin()).toBe('https://orbit.example.com')

  document.querySelector('meta[name="orbit-app-server"]')?.remove()
  expect(linkOrigin()).toBe(window.location.origin)
})

test('serverIsOlder compares the server with the embedded web app', () => {
  expect(serverIsOlder('0.5.1', '0.6.0')).toBe(true)
  expect(serverIsOlder('0.6.0', '0.6.1')).toBe(true)
  expect(serverIsOlder('v0.6.0', '1.0.0')).toBe(true)
  expect(serverIsOlder('0.6.0-beta.1', '0.6.0')).toBe(true)
  expect(serverIsOlder('0.6.0', '0.6.0')).toBe(false)
  expect(serverIsOlder('0.7.0', '0.6.0')).toBe(false)
  expect(serverIsOlder('0.10.0', '0.9.9')).toBe(false)
  // Before 0.4.0 a server names no version.
  expect(serverIsOlder(null, '0.6.0')).toBe(true)
  expect(serverIsOlder(undefined, '0.6.0')).toBe(true)
  // Development builds and an app without a known version are not compared.
  expect(serverIsOlder('dev', '0.6.0')).toBe(false)
  expect(serverIsOlder('0.5.0', '')).toBe(false)
})
