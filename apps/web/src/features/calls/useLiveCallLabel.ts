import { liveCallLabel, liveConversationIds } from '@orbit/calls/state'
import { useChatContext } from '@/features/chat/api/chatContext'
import { useConversations } from '@/features/chat/api/queries'
import { conversationTitle, useChatPeople } from '@/features/chat/components/messages/people'
import { useCallStore } from './store'

/** "Live call: #general" while a conversation of the user has an open call: the mark of the Chat link. */
export function useLiveCallLabel(): string | undefined {
  // one string, so a mute or a camera change of a call does not render the shell again
  const live = useCallStore((store) => liveConversationIds(store.calls).join(','))
  const { currentUserId } = useChatContext()
  const people = useChatPeople()
  const conversations = useConversations().data ?? []
  const ids = new Set(live.split(','))
  // a channel the user left keeps its call in the store until the next read: it has no row, so it has no mark
  return liveCallLabel(
    conversations
      .filter((conversation) => ids.has(conversation.id) && conversation.isMember && !conversation.archived)
      .map((conversation) => conversationTitle(conversation, people, currentUserId)),
  )
}
