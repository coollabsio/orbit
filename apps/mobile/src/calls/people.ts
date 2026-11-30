import { useMembers } from '../queries'
import { useCallStore } from './store'

/**
 * Name and picture of a member of the open workspace, by user id. With `inCall`, of the workspace of the app's call,
 * which goes on while the app shows another one.
 */
export function usePerson({ inCall = false } = {}): (userId: string) => { id: string; name: string; url?: string | null } {
  const callWorkspaceId = useCallStore((state) => state.sessionWorkspaceId)
  const members = useMembers(inCall ? callWorkspaceId : null).data ?? []
  return (userId) => {
    const member = members.find((entry) => entry.user_id === userId)
    return { id: userId, name: member?.display_name ?? 'Someone', url: member?.avatar_url ?? null }
  }
}
