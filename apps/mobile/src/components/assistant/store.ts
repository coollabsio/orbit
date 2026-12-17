import { useSyncExternalStore } from 'react'

// The conversation open in the assistant, kept while the sheet is closed: opening a task from an answer closes the
// sheet, and the button brings the person back to the same conversation.
let conversationId: string | null = null
// The message a new conversation starts with: kept while the conversation is created and its chat mounts.
let pendingText: string | null = null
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

export function setPendingText(text: string): void {
  pendingText = text
}

/** The waiting first message, once. */
export function takePendingText(): string | null {
  const text = pendingText
  pendingText = null
  return text
}
