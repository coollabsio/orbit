/**
 * The accounts saved on this device: one session per Orbit server and user, and the one that is open. Pure, so the
 * rules are tested without the keychain (`session.ts` stores it).
 */
/** A Cloudflare Access service token: the app sends it on every request to a server behind Cloudflare Access. */
export interface ProxyAccess {
  clientId: string
  clientSecret: string
}

export interface StoredSession {
  server: string
  token: string
  access?: ProxyAccess
  /** Missing only on a session saved before accounts existed, until the server confirms it. */
  userId?: string
  name?: string
  email?: string
  /** The workspace the user chose last in this account. */
  workspaceId?: string
}

export interface Accounts {
  list: StoredSession[]
  /** `accountKey` of the open account; `null` when none is open (signed out, or the open one ended). */
  active: string | null
}

export const NO_ACCOUNTS: Accounts = { list: [], active: null }

export const accountKey = (account: Pick<StoredSession, 'server' | 'userId'>) => `${account.server} ${account.userId ?? ''}`

export const activeAccount = (accounts: Accounts) => accounts.list.find((account) => accountKey(account) === accounts.active) ?? null

/** `orbit.example.com`: the server without its scheme, as the account rows show it. */
export const serverHost = (server: string) => server.replace(/^https?:\/\//, '')

/** The headers of the service token; none without one. */
export const proxyHeaders = (access: ProxyAccess | undefined): Record<string, string> =>
  access ? { 'CF-Access-Client-Id': access.clientId, 'CF-Access-Client-Secret': access.clientSecret } : {}

/** The headers of a request that the app sends to the account's server by hand (files, images, sockets). */
export const sessionHeaders = (session: Pick<StoredSession, 'token' | 'access'>): Record<string, string> => ({ Authorization: `Bearer ${session.token}`, ...proxyHeaders(session.access) })

const isAccess = (value: unknown): value is ProxyAccess =>
  typeof value === 'object' && value !== null && typeof (value as ProxyAccess).clientId === 'string' && typeof (value as ProxyAccess).clientSecret === 'string'

const isSession = (value: unknown): value is StoredSession =>
  typeof value === 'object' &&
  value !== null &&
  typeof (value as StoredSession).server === 'string' &&
  typeof (value as StoredSession).token === 'string' &&
  ((value as StoredSession).access === undefined || isAccess((value as StoredSession).access))

/** The stored accounts, or the one session (and workspace) an older version saved. Bad data reads as no accounts. */
export function parseAccounts(raw: string | null, legacySession: string | null, legacyWorkspace: string | null): Accounts {
  try {
    if (raw) {
      const value = JSON.parse(raw) as Partial<Accounts>
      const list = Array.isArray(value.list) ? value.list.filter(isSession) : []
      const active = typeof value.active === 'string' && list.some((account) => accountKey(account) === value.active) ? value.active : null
      return { list, active }
    }
    if (legacySession) {
      const session: unknown = JSON.parse(legacySession)
      if (!isSession(session)) return NO_ACCOUNTS
      const account: StoredSession = { server: session.server, token: session.token, ...(legacyWorkspace ? { workspaceId: legacyWorkspace } : {}) }
      return { list: [account], active: accountKey(account) }
    }
  } catch {
    // unreadable: start signed out
  }
  return NO_ACCOUNTS
}

/** Saves a signed-in account and opens it. Signing in again to the same user on the same server replaces the old session. */
export function addAccount(accounts: Accounts, account: StoredSession): Accounts {
  const key = accountKey(account)
  const list = accounts.list.filter((item) => accountKey(item) !== key)
  return { list: [...list, account], active: key }
}

/** Removes an account; when it was the open one, none is open. */
export function removeAccount(accounts: Accounts, key: string): Accounts {
  return { list: accounts.list.filter((item) => accountKey(item) !== key), active: accounts.active === key ? null : accounts.active }
}

/**
 * Changes one account in place (the user's name after a check, the chosen workspace). A change of the key (a session
 * from an older version learns its user) also moves the open account.
 */
export function updateAccount(accounts: Accounts, key: string, change: Partial<StoredSession>): Accounts {
  const current = accounts.list.find((item) => accountKey(item) === key)
  if (!current) return accounts
  const next = { ...current, ...change }
  const nextKey = accountKey(next)
  // the same user was also saved under its full key: keep one entry
  const list = accounts.list.filter((item) => accountKey(item) !== nextKey || item === current).map((item) => (item === current ? next : item))
  return { list, active: accounts.active === key ? nextKey : accounts.active }
}
