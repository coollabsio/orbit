import { QueryClient } from '@tanstack/react-query'
import { createContext, type ReactNode, use, useEffect, useRef, useState } from 'react'

import { accountKey, type Accounts, activeAccount, addAccount, NO_ACCOUNTS, removeAccount, type StoredSession, updateAccount } from './data/accounts'
import { createClient, currentUser, type OrbitClient, signOut as endSession, type User } from './data/orbit'
import { retryQuery } from './data/query-retry'
import { launchErrorEndsSession } from './data/session-launch'
import { loadAccounts, saveAccounts } from './session'
import { runBeforeSignOut } from './sign-out'

export type SessionState =
  | { status: 'loading' }
  | { status: 'signed_out'; error?: string }
  /** The saved session could not be checked (offline, a 5xx): it is kept, and `retry` checks it again. */
  | { status: 'offline'; session: StoredSession; error: string }
  /** `queries` is the account's own cache: data of one account never shows in another. */
  | { status: 'signed_in'; session: StoredSession; user: User; client: OrbitClient; queries: QueryClient }

interface SessionContextValue {
  state: SessionState
  /** Every account saved on this device, the open one too. */
  accounts: StoredSession[]
  /** Saves the account and opens it; another open account stays saved. */
  signIn: (session: StoredSession, user: User) => Promise<void>
  /** Ends the open account's session and removes it; the next saved account opens, if there is one. */
  signOut: () => Promise<void>
  /** Opens another saved account. */
  switchAccount: (key: string) => Promise<void>
  /** Checks the saved session again after `offline`. */
  retry: () => Promise<void>
  /** The signed-in user after a profile change. */
  setUser: (user: User) => void
  /** Remembers the workspace the user chose in the open account. */
  setWorkspace: (id: string) => void
}

const SessionContext = createContext<SessionContextValue | null>(null)

export const errorMessage = (error: unknown) => (error instanceof Error ? error.message : String(error))

// Live sockets keep the data fresh; a refetch on every mount would only repeat it.
export const newQueryClient = () => new QueryClient({ defaultOptions: { queries: { staleTime: 30_000, retry: retryQuery } } })

const withUser = (session: StoredSession, user: User): StoredSession => ({ ...session, userId: user.id, name: user.display_name, email: user.email })

export function SessionProvider({ children }: { children: ReactNode }) {
  const [state, setState] = useState<SessionState>({ status: 'loading' })
  const [accounts, setAccounts] = useState<Accounts>(NO_ACCOUNTS)
  /** The saved accounts as of now: a change saves on top of the last one, not of a render's copy. */
  const saved = useRef<Accounts>(NO_ACCOUNTS)
  /** The session the current client belongs to: a late 401 from a session that already ended must not end the next one. */
  const current = useRef<StoredSession | null>(null)

  const change = (next: (accounts: Accounts) => Accounts) => {
    saved.current = next(saved.current)
    setAccounts(saved.current)
    return saveAccounts(saved.current)
  }

  /** The open session was revoked or expired: it is removed, and the sign-in screen lists the other saved accounts. */
  const expire = () => {
    current.current = null
    const key = saved.current.active
    if (key) void change((accounts) => removeAccount(accounts, key)).catch(() => undefined)
    setState({ status: 'signed_out', error: 'Your session ended. Sign in again.' })
  }

  /** One client and one query cache per opened session. A 401 means the session was revoked or expired. */
  const open = (session: StoredSession) => {
    current.current = session
    const queries = newQueryClient()
    const client = createClient(session.server, () => session.token, {
      access: session.access,
      onUnauthorized: () => {
        if (current.current === session) expire()
      },
      // a write the workspace's subscription refused: fetch the billing state again, so the banner shows at once
      onPaymentRequired: () => void queries.invalidateQueries({ queryKey: ['billing'] }),
    })
    return { client, queries }
  }

  /** Opens a saved session if the server still accepts it. A 401 already signed out through the client. */
  const resume = async (session: StoredSession) => {
    const { client, queries } = open(session)
    try {
      const user = await currentUser(client)
      if (current.current !== session) return
      const next = withUser(session, user)
      // a session saved before accounts existed learns its user here; the name follows profile changes
      await change((accounts) => updateAccount(accounts, accountKey(session), next)).catch(() => undefined)
      setState({ status: 'signed_in', session: next, user, client, queries })
    } catch (error) {
      if (!launchErrorEndsSession(error) && current.current === session) setState({ status: 'offline', session, error: errorMessage(error) })
    }
  }

  useEffect(() => {
    void (async () => {
      saved.current = await loadAccounts().catch(() => NO_ACCOUNTS)
      setAccounts(saved.current)
      const session = activeAccount(saved.current)
      if (!session) return setState({ status: 'signed_out' })
      await resume(session)
    })()
  }, [])

  const retry = async () => {
    if (state.status === 'offline') await resume(state.session)
  }

  const signIn = async (session: StoredSession, user: User) => {
    const account = withUser(session, user)
    await change((accounts) => addAccount(accounts, account))
    setState({ status: 'signed_in', session: account, user, ...open(account) })
  }

  const switchAccount = async (key: string) => {
    const target = saved.current.list.find((account) => accountKey(account) === key)
    if (!target) return
    // a call of the open account ends, and its phone stops ringing for it
    if (state.status === 'signed_in') await runBeforeSignOut()
    setState({ status: 'loading' })
    await change((accounts) => ({ ...accounts, active: key })).catch(() => undefined)
    await resume(target)
  }

  const signOut = async () => {
    if (state.status === 'signed_in') await runBeforeSignOut()
    current.current = null
    if (state.status === 'signed_in') await endSession(state.client).catch(() => undefined)
    const key = saved.current.active
    if (key) await change((accounts) => removeAccount(accounts, key)).catch(() => undefined)
    const next = saved.current.list[0]
    if (next) return switchAccount(accountKey(next))
    setState({ status: 'signed_out' })
  }

  const setUser = (user: User) => setState((current) => (current.status === 'signed_in' ? { ...current, user } : current))

  const setWorkspace = (id: string) => {
    const key = saved.current.active
    if (key) void change((accounts) => updateAccount(accounts, key, { workspaceId: id })).catch(() => undefined)
  }

  return <SessionContext value={{ state, accounts: accounts.list, signIn, signOut, switchAccount, retry, setUser, setWorkspace }}>{children}</SessionContext>
}

export function useSession(): SessionContextValue {
  const value = use(SessionContext)
  if (!value) throw new Error('useSession must be used inside <SessionProvider>')
  return value
}

/**
 * The signed-in client, user and sign-out, also with no workspace (`useOrbit()` needs one): the account screens that
 * work without a workspace, such as deleting the account, use this.
 */
export function useSignedIn() {
  const { state, signOut } = useSession()
  if (state.status !== 'signed_in') throw new Error('useSignedIn needs a signed-in session')
  return { client: state.client, user: state.user, signOut }
}
