import { storage } from './storage'

export interface StoredSession {
  server: string
  token: string
}

const KEY = 'orbit.session'

/** Set once the items below were written again with the storage's accessibility (readable after first unlock). */
const UPGRADED = 'orbit.keychain.after-first-unlock'

/**
 * Items written before calls rang the iPhone are readable only while it is unlocked: they are written again once, so
 * a call answered on the lock screen can read the session. A locked phone cannot read them yet: it tries again later.
 */
async function upgradeKeychain() {
  if ((await storage.get(UPGRADED)) === '1') return
  for (const key of [KEY, WORKSPACE_KEY]) {
    const value = await storage.get(key)
    if (value !== null) await storage.set(key, value)
  }
  await storage.set(UPGRADED, '1')
}

export async function loadSession(): Promise<StoredSession | null> {
  await upgradeKeychain().catch(() => {})
  const raw = await storage.get(KEY)
  if (!raw) return null
  try {
    const value = JSON.parse(raw)
    return typeof value?.server === 'string' && typeof value?.token === 'string' ? value : null
  } catch {
    return null
  }
}

export const saveSession = (session: StoredSession) => storage.set(KEY, JSON.stringify(session))

export const clearSession = () => storage.remove(KEY)

const WORKSPACE_KEY = 'orbit.workspace'

/** The workspace the user chose last, so the app opens where they left it. */
export const loadWorkspaceId = () => storage.get(WORKSPACE_KEY)

export const saveWorkspaceId = (id: string) => storage.set(WORKSPACE_KEY, id)
