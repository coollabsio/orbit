import { expect, test } from 'bun:test'
import type { MailAdmin } from '@orbit/api/generated/types.gen'
import { firstOpenServerStep, serverSteps } from './mailServerSetup'

const ready: MailAdmin = {
  direct_sending: false,
  enabled: true,
  hostname: 'mx.example.com',
  hostname_source: 'settings',
  listener: {
    address: '0.0.0.0:25',
    bridge_peers: 0,
    loopback_peers: 0,
    last_peer_ip: '203.0.113.7',
    running: true,
    cert: { covers_hostname: true, expires_at: '2027-02-01T00:00:00Z', expires_soon: false, names: ['mx.example.com'] },
  },
  mail_enabled: true,
  mode: 'direct',
  ptr: { status: 'ok', addresses: [{ ip: '198.51.100.1', names: ['mx.example.com'] }] },
  test_domains: [{ id: 'd1', name: 'example.com', workspace_id: 'w1' }],
} as MailAdmin

const states = (admin: MailAdmin, hasProviders = false) =>
  Object.fromEntries(serverSteps(admin, hasProviders).map((step) => [step.key, step.state]))

test('a ready server has every step done and nothing open', () => {
  const steps = serverSteps(ready, false)
  expect(steps.map((step) => step.key)).toEqual(['mail', 'listener', 'hostname', 'address', 'certificate', 'domain', 'test'])
  expect(steps.every((step) => step.state === 'done' && step.fix === undefined)).toBe(true)
  expect(firstOpenServerStep(steps)).toBeNull()
})

test('a fresh server opens the first step and blocks the steps that need a hostname', () => {
  const fresh = {
    ...ready,
    enabled: false,
    mail_enabled: false,
    hostname: null,
    listener: { ...ready.listener, running: false, cert: null, last_peer_ip: null },
    ptr: { status: 'no_hostname', addresses: [] },
    test_domains: [],
  } as MailAdmin
  expect(states(fresh)).toEqual({ mail: 'todo', listener: 'todo', hostname: 'todo', address: 'blocked', certificate: 'blocked', domain: 'todo', test: 'todo' })
  expect(firstOpenServerStep(serverSteps(fresh, false))).toBe('mail')
})

test('a missing A record, a wrong certificate and a hidden client address are the open steps', () => {
  const broken = {
    ...ready,
    ptr: { status: 'no_address', addresses: [] },
    listener: { ...ready.listener, loopback_peers: 2, cert: { ...ready.listener.cert!, covers_hostname: false, names: ['old.example.com'] } },
  } as MailAdmin
  const steps = serverSteps(broken, false)
  expect(states(broken)).toMatchObject({ address: 'todo', certificate: 'problem', test: 'problem' })
  expect(steps.find((step) => step.key === 'certificate')?.summary).toBe('Names old.example.com')
  expect(firstOpenServerStep(steps)).toBe('address')
})

test('reverse DNS is a recommended step only when a route sends directly', () => {
  const steps = serverSteps({ ...ready, direct_sending: true, ptr: { status: 'mismatch', addresses: [{ ip: '198.51.100.1', names: [], matches: false }] } }, false)
  const ptr = steps.at(-1)!
  expect([ptr.key, ptr.state, ptr.optional, ptr.summary]).toEqual(['ptr', 'todo', true, '198.51.100.1 → no PTR'])
  expect(firstOpenServerStep(steps)).toBeNull()
})

test('in relay mode a missing certificate is optional', () => {
  const relay = { ...ready, mode: 'relay', listener: { ...ready.listener, cert: null } } as MailAdmin
  const certificate = serverSteps(relay, false).find((step) => step.key === 'certificate')!
  expect([certificate.state, certificate.optional]).toEqual(['todo', true])
})
