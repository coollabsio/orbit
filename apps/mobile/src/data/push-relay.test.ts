import { afterEach, expect, test } from 'bun:test'

import { PushRelayError, registerWithRelay } from './push-relay'

const realFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = realFetch
})

const KEY = 'ab'.repeat(32)
const body = { token: 'f00d', environment: 'production' as const }

function answer(status: number, json: unknown) {
  const calls: { url: string; init: RequestInit }[] = []
  globalThis.fetch = (async (url: string, init: RequestInit) => {
    calls.push({ url, init })
    return new Response(typeof json === 'string' ? json : JSON.stringify(json), { status })
  }) as unknown as typeof fetch
  return calls
}

const code = (promise: Promise<unknown>) =>
  promise.then(
    () => null,
    (error) => (error instanceof PushRelayError ? error.code : 'not a PushRelayError'),
  )

test('posts the token and environment, and returns the device and its key', async () => {
  const calls = answer(200, { device: 'abc_-', device_key: KEY })
  expect(await registerWithRelay('https://push.example.com/', body)).toEqual({ device: 'abc_-', device_key: KEY })
  expect(calls[0].url).toBe('https://push.example.com/push/v1/devices')
  expect(calls[0].init.method).toBe('POST')
  expect(JSON.parse(String(calls[0].init.body))).toEqual(body)
})

test('names the error the relay gives', async () => {
  answer(400, { error: 'bad_request' })
  expect(await code(registerWithRelay('https://r', body))).toBe('bad_request')
  answer(429, { error: 'rate_limited' })
  expect(await code(registerWithRelay('https://r', body))).toBe('rate_limited')
})

test('falls back on the status when the error body is not the relay’s', async () => {
  answer(429, '<html>slow down</html>')
  expect(await code(registerWithRelay('https://r', body))).toBe('rate_limited')
  answer(502, '<html>bad gateway</html>')
  expect(await code(registerWithRelay('https://r', body))).toBe('unreachable')
})

test('refuses an answer without a device or a 64-hex key', async () => {
  answer(200, { device: 'abc', device_key: 'short' })
  expect(await code(registerWithRelay('https://r', body))).toBe('bad_response')
  answer(200, { device_key: KEY })
  expect(await code(registerWithRelay('https://r', body))).toBe('bad_response')
})

test('a network failure is unreachable', async () => {
  globalThis.fetch = (async () => {
    throw new TypeError('Network request failed')
  }) as unknown as typeof fetch
  expect(await code(registerWithRelay('https://r', body))).toBe('unreachable')
})
