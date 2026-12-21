import type { OutgoingFile } from '@orbit/assistant'
import { useSyncExternalStore } from 'react'

// The conversation open in the assistant of each workspace, kept while the sheet is closed: opening a task from an
// answer closes the sheet, and the button brings the person back to the same conversation.
const conversations = new Map<string, string>()
// The message each new conversation starts with: kept while the conversation is created and its chat mounts.
export type FirstMessage = { text: string; files: OutgoingFile[] }
const firstMessages = new Map<string, FirstMessage>()
const listeners = new Set<() => void>()

export function selectConversation(workspaceId: string, id: string | null): void {
  if (id === null) conversations.delete(workspaceId)
  else conversations.set(workspaceId, id)
  for (const listener of listeners) listener()
}

/** The conversation open in the workspace's assistant, or null for a new chat. */
export function selectedConversation(workspaceId: string): string | null {
  return conversations.get(workspaceId) ?? null
}

export function useSelectedConversation(workspaceId: string): string | null {
  return useSyncExternalStore(
    (listener) => {
      listeners.add(listener)
      return () => listeners.delete(listener)
    },
    () => selectedConversation(workspaceId),
  )
}

export function setFirstMessage(conversationId: string, message: FirstMessage): void {
  firstMessages.set(conversationId, message)
}

/** The first message waiting for this conversation, once. */
export function takeFirstMessage(conversationId: string): FirstMessage | undefined {
  const message = firstMessages.get(conversationId)
  firstMessages.delete(conversationId)
  return message
}
