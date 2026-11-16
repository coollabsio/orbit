import { useMembers } from '../queries'

/** Name and picture of a workspace member, by user id. */
export function usePerson(): (userId: string) => { id: string; name: string; url?: string | null } {
  const members = useMembers().data ?? []
  return (userId) => {
    const member = members.find((entry) => entry.user_id === userId)
    return { id: userId, name: member?.display_name ?? 'Someone', url: member?.avatar_url ?? null }
  }
}
