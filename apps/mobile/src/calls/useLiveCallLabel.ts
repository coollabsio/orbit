import { liveCallLabel, liveConversationIds } from '@orbit/calls/state'

import { conversationTitle } from '../data/chat'
import { useOrbit } from '../orbit-context'
import { useConversations, usePeople } from '../queries'
import { useCallStore } from './store'

/** "Live call: #general" while a conversation of the user has an open call: the mark of the Chat link (as on the web). */
export function useLiveCallLabel(): string | undefined {
  const live = useCallStore((state) => liveConversationIds(state.calls).join(','))
  const { user } = useOrbit()
  const people = usePeople()
  const conversations = useConversations().data ?? []
  const ids = new Set(live.split(','))
  return liveCallLabel(
    conversations
      .filter((conversation) => ids.has(conversation.id) && conversation.member_ids.includes(user.id) && !conversation.archived)
      .map((conversation) => `${conversation.kind === 'dm' ? '' : '#'}${conversationTitle(conversation, people, user.id)}`),
  )
}
