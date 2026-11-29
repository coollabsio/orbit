import { useQuery } from '@tanstack/react-query'
import { createContext, type ReactNode, use, useEffect, useMemo, useState } from 'react'

import { accountKeys, authOptions } from './data/account-api'
import { billingKey, workspaceBilling } from './data/billing'
import { isGuestRole } from './data/guest'
import { cancelAll as cancelAllUploads } from './drive/uploadQueue'
import { keys } from './data/keys'
import { type OrbitClient, type User, type WorkspaceRecord, workspaces as listWorkspaces } from './data/orbit'
import { loadWorkspaceId, saveWorkspaceId, type StoredSession } from './session'
import { useSession } from './session-context'
// not the `./ui` barrel: its `Avatar` reads this context, and the barrel would make a require cycle
import { ErrorView, LoadingView } from './ui/StateView'

export interface Orbit {
  client: OrbitClient
  session: StoredSession
  user: User
  workspace: WorkspaceRecord
  workspaceId: string
  workspaces: WorkspaceRecord[]
  selectWorkspace: (id: string) => void
  signOut: () => Promise<void>
  setUser: (user: User) => void
}

const OrbitContext = createContext<Orbit | null>(null)

/**
 * The signed-in session and its current workspace: the one the user chose last, else the first. Renders its children
 * only once both are known, so every screen below can rely on `useOrbit()`.
 */
export function OrbitProvider({ children, noWorkspace }: { children: ReactNode; /** Shown while the user has no workspace. */ noWorkspace: ReactNode }) {
  const { state, signOut, setUser } = useSession()
  if (state.status !== 'signed_in') throw new Error('OrbitProvider needs a signed-in session')
  const { client, session, user } = state
  const list = useQuery({ queryKey: keys.workspaces, queryFn: () => listWorkspaces(client) })
  /** `undefined` while the stored choice loads. */
  const [chosen, setChosen] = useState<string | null | undefined>(undefined)

  useEffect(() => {
    void loadWorkspaceId().then(setChosen, () => setChosen(null))
  }, [])

  const workspaceId = list.data?.find((item) => item.id === chosen && !item.deleted_at)?.id ?? list.data?.find((item) => !item.deleted_at)?.id
  // an upload belongs to the workspace it started in: any change of workspace stops them
  useEffect(() => () => void cancelAllUploads(), [workspaceId])

  const live = useMemo(() => list.data?.filter((workspace) => !workspace.deleted_at), [list.data])
  const workspace = live?.find((item) => item.id === chosen) ?? live?.[0]
  // one value until the session or the workspace changes: a new object would render every `useOrbit()` again
  const value = useMemo(() => {
    if (!live || !workspace) return null
    const selectWorkspace = (id: string) => {
      setChosen(id)
      void saveWorkspaceId(id)
    }
    return { client, session, user, workspace, workspaceId: workspace.id, workspaces: live, selectWorkspace, signOut, setUser }
  }, [client, session, user, workspace, live, signOut, setUser])

  if (!list.data) {
    if (list.isError) return <ErrorView error={list.error} onRetry={() => void list.refetch()} />
    return <LoadingView />
  }
  if (chosen === undefined) return <LoadingView />
  if (!value) return noWorkspace

  return (
    <OrbitContext value={value}><BillingReady>{children}</BillingReady></OrbitContext>
  )
}

/**
 * Orbit Cloud: the first screen waits for the billing state, so the trial or read-only line above the dock is there
 * from the start and does not push the screen up when it arrives. A failed request does not hold the app.
 */
function BillingReady({ children }: { children: ReactNode }) {
  const { client, workspaceId } = useOrbit()
  const options = useQuery({ queryKey: accountKeys.authOptions, queryFn: () => authOptions(client), staleTime: Infinity })
  const enabled = options.data?.billing_enabled ?? false
  const billing = useQuery({ queryKey: billingKey(workspaceId), queryFn: () => workspaceBilling(client, workspaceId), enabled })
  const [ready, setReady] = useState(false)
  if (!ready && options.isFetched && (!enabled || billing.isFetched)) setReady(true)
  return ready ? children : <LoadingView />
}

/** `useOrbit()` for parts that also render outside a session (`src/ui`): `null` there. */
export function useOrbitIfSignedIn(): Orbit | null {
  return use(OrbitContext)
}

export function useOrbit(): Orbit {
  const value = use(OrbitContext)
  if (!value) throw new Error('useOrbit must be used inside <OrbitProvider>')
  return value
}

/** A guest of the current workspace: it sees only Chat, its own channels and the people in them (`data/guest.ts`). */
export function useIsGuest(): boolean {
  return isGuestRole(useOrbit().workspace.role)
}
