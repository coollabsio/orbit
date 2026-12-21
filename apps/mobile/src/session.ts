import { type Accounts, parseAccounts } from './data/accounts'
import { storage } from './storage'

export type { StoredSession } from './data/accounts'

const KEY = 'orbit.accounts'
// what versions before accounts saved: read once, then removed
const LEGACY_SESSION_KEY = 'orbit.session'
const LEGACY_WORKSPACE_KEY = 'orbit.workspace'

export async function loadAccounts(): Promise<Accounts> {
  const [raw, legacySession, legacyWorkspace] = await Promise.all([storage.get(KEY), storage.get(LEGACY_SESSION_KEY), storage.get(LEGACY_WORKSPACE_KEY)])
  return parseAccounts(raw, legacySession, legacyWorkspace)
}

export async function saveAccounts(accounts: Accounts) {
  await storage.set(KEY, JSON.stringify(accounts))
  await Promise.all([storage.remove(LEGACY_SESSION_KEY), storage.remove(LEGACY_WORKSPACE_KEY)])
}
