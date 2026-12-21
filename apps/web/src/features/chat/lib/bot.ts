import type { Message } from '../api/types'

/** The id Orbit types and answers under in chat (the server's AssistantSenderID): no member has it. */
export const ORBIT_SENDER_ID = '00000000-0000-7000-8000-00000000a551'

/**
 * A message that the current user wrote as themself. An integration's message is nobody's own, also not of the member
 * who set the integration up (its `authorId`): it counts as unread for them, and they cannot edit it.
 */
export function isOwnMessage(message: Pick<Message, 'authorId' | 'bot'>, currentUserId: string | null): boolean {
  return !message.bot && message.authorId === currentUserId
}

/**
 * Whether the current user deletes a message: their own, Orbit's answer to them (it is theirs, as the server sees it),
 * an integration's message when they created the channel, and any message for a moderator.
 */
export function canDeleteMessage(
  message: Pick<Message, 'authorId' | 'bot'>,
  currentUserId: string | null,
  { moderator, createdChannel }: { moderator: boolean; createdChannel: boolean },
): boolean {
  if (moderator) return true
  if (message.bot?.kind === 'assistant') return message.authorId === currentUserId
  if (message.bot) return createdChannel
  return message.authorId === currentUserId
}
