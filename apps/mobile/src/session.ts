import { type Accounts, parseAccounts } from './data/accounts'
import { storage } from './storage'

export type { StoredSession } from './data/accounts'

const KEY = 'orbit.accounts'
// what versions before accounts saved: read once, then removed
const LEGACY_SESSION_KEY = 'orbit.session'
const LEGACY_WORKSPACE_KEY = 'orbit.workspace'

/** Set once the items below were written again with the storage's accessibility (readable after first unlock). */
const UPGRADED = 'orbit.keychain.after-first-unlock'

/**
 * Items written before calls rang the iPhone are readable only while it is unlocked: they are written again once, so
 * a call answered on the lock screen can read the session. A locked phone cannot read them yet: it tries again later.
 */
async function upgradeKeychain() {
  if ((await storage.get(UPGRADED)) === '1') return
  for (const key of [KEY, LEGACY_SESSION_KEY, LEGACY_WORKSPACE_KEY]) {
    const value = await storage.get(key)
    if (value !== null) await storage.set(key, value)
  }
  await storage.set(UPGRADED, '1')
}

export async function loadAccounts(): Promise<Accounts> {
  await upgradeKeychain().catch(() => {})
  const [raw, legacySession, legacyWorkspace] = await Promise.all([storage.get(KEY), storage.get(LEGACY_SESSION_KEY), storage.get(LEGACY_WORKSPACE_KEY)])
  return parseAccounts(raw, legacySession, legacyWorkspace)
}

export async function saveAccounts(accounts: Accounts) {
  await storage.set(KEY, JSON.stringify(accounts))
  await Promise.all([storage.remove(LEGACY_SESSION_KEY), storage.remove(LEGACY_WORKSPACE_KEY)])
}
