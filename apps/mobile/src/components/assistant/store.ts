import { useSyncExternalStore } from 'react'

// The conversation open in the assistant, kept while the sheet is closed: opening a task from an answer closes the
// sheet, and the button brings the person back to the same conversation.
let conversationId: string | null = null
// The message each new conversation starts with: kept while the conversation is created and its chat mounts.
const firstMessages = new Map<string, string>()
const listeners = new Set<() => void>()

export function selectConversation(id: string | null): void {
  conversationId = id
  for (const listener of listeners) listener()
}

export function useSelectedConversation(): string | null {
  return useSyncExternalStore(
    (listener) => {
      listeners.add(listener)
      return () => listeners.delete(listener)
    },
    () => conversationId,
  )
}

export function setFirstMessage(conversationId: string, text: string): void {
  firstMessages.set(conversationId, text)
}

/** The first message waiting for this conversation, once. */
export function takeFirstMessage(conversationId: string): string | undefined {
  const text = firstMessages.get(conversationId)
  firstMessages.delete(conversationId)
  return text
}
