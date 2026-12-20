import { expect, test } from 'bun:test'

import { accountKey, activeAccount, addAccount, NO_ACCOUNTS, parseAccounts, removeAccount, sessionHeaders, updateAccount } from './accounts'

const cloud = { server: 'https://app.orbit.so', token: 't1', userId: 'u1', name: 'Ada', email: 'ada@example.com' }
const own = { server: 'https://orbit.example.com', token: 't2', userId: 'u9' }

test('reads the session an older version saved as the one open account', () => {
  const accounts = parseAccounts(null, JSON.stringify({ server: cloud.server, token: 'old' }), 'w1')
  expect(accounts.list).toEqual([{ server: cloud.server, token: 'old', workspaceId: 'w1' }])
  expect(activeAccount(accounts)?.token).toBe('old')
})

test('reads bad or missing data as no accounts', () => {
  expect(parseAccounts(null, null, null)).toEqual(NO_ACCOUNTS)
  expect(parseAccounts('{', null, null)).toEqual(NO_ACCOUNTS)
  expect(parseAccounts(null, '{"server":1}', null)).toEqual(NO_ACCOUNTS)
  // an open key that matches no account opens none
  expect(parseAccounts(JSON.stringify({ list: [cloud, { server: 2 }], active: 'gone' }), null, null)).toEqual({ list: [cloud], active: null })
})

test('a new sign-in opens its account; the same user again replaces the old session', () => {
  let accounts = addAccount(NO_ACCOUNTS, cloud)
  accounts = addAccount(accounts, own)
  expect(activeAccount(accounts)).toEqual(own)
  accounts = addAccount(accounts, { ...cloud, token: 't3' })
  expect(accounts.list.map((item) => item.token)).toEqual(['t2', 't3'])
  expect(activeAccount(accounts)?.token).toBe('t3')
})

test('removing the open account leaves none open, removing another keeps it', () => {
  const both = addAccount(addAccount(NO_ACCOUNTS, cloud), own)
  expect(removeAccount(both, accountKey(cloud))).toEqual({ list: [own], active: accountKey(own) })
  expect(removeAccount(both, accountKey(own))).toEqual({ list: [cloud], active: null })
})

test('an older session that learns its user moves the open key and drops a duplicate', () => {
  const legacy = parseAccounts(null, JSON.stringify({ server: cloud.server, token: 'old' }), null)
  const withDuplicate = { list: [cloud, ...legacy.list], active: legacy.active }
  const next = updateAccount(withDuplicate, legacy.active!, { userId: 'u1', name: 'Ada' })
  expect(next.list).toEqual([{ server: cloud.server, token: 'old', userId: 'u1', name: 'Ada' }])
  expect(next.active).toBe(accountKey(cloud))
})

test('keeps a saved service token and drops an account with a broken one', () => {
  const behindAccess = { ...cloud, token: 'with-access', access: { clientId: 'id.access', clientSecret: 'secret' } }
  const broken = { ...cloud, token: 'broken', access: { clientId: 'id.access' } }
  expect(parseAccounts(JSON.stringify({ list: [behindAccess, broken], active: null }), null, null).list).toEqual([behindAccess])
})

test('sends the service token only when the account has one', () => {
  expect(sessionHeaders({ token: 't' })).toEqual({ Authorization: 'Bearer t' })
  expect(sessionHeaders({ token: 't', access: { clientId: 'id.access', clientSecret: 'secret' } })).toEqual({
    Authorization: 'Bearer t',
    'CF-Access-Client-Id': 'id.access',
    'CF-Access-Client-Secret': 'secret',
  })
})
