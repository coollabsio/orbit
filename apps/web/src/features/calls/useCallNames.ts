import { useQueryClient } from '@tanstack/react-query'
import { useChatContext } from '@/features/chat/api/chatContext'
import { chatKeys } from '@/features/chat/api/keys'
import type { Conversation } from '@/features/chat/api/types'
import { conversationTitle, useChatPeople } from '@/features/chat/components/messages/people'
import { useConversations } from '@/features/chat/api/queries'
import { useMembers } from '@/features/workspaces/api'
import { useCallStore } from './store'

/** The people and the title of this tab's call. The call goes on in another workspace, so they are of its own one. */
export function useCallNames() {
  const { currentUserId, workspaceId } = useChatContext()
  const callWorkspaceId = useCallStore((store) => store.sessionWorkspaceId) ?? workspaceId
  const conversationId = useCallStore((store) => store.active?.conversationId)
  const queryClient = useQueryClient()
  const people = useChatPeople()
  const members = useMembers(callWorkspaceId).data ?? []
  const here = useConversations().data
  const conversations = callWorkspaceId === workspaceId ? here : queryClient.getQueryData<Conversation[]>(chatKeys.conversations(callWorkspaceId))
  const byId = new Map(members.map((member) => [member.id, member]))
  const conversation = conversations?.find((entry) => entry.id === conversationId)
  return { byId, title: conversation ? conversationTitle(conversation, { ...people, byId }, currentUserId) : 'Call' }
}
