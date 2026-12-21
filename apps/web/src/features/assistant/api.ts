import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { DefaultChatTransport, type UIMessage } from 'ai'
import { useCallback } from 'react'
import {
  cancelAssistantRun,
  createAssistantConversation,
  deleteAssistantConversation,
  getAssistantConversation,
  getAssistantStatus,
  listAssistantChatPrompts,
  listAssistantConversations,
  renameAssistantConversation,
  undoAssistantCall,
  uploadAssistantFile,
} from '@orbit/api/generated/sdk.gen'
import type { AssistantFile, AssistantPageContext } from '@orbit/api/generated/types.gen'
import { requestMessage, type ChatPrompt } from '@orbit/assistant'
import { ApiProblem } from '@orbit/api/problem'
import { apiClient, CONTRACT_ID } from '@/api/client'
import { queryKeys } from '@/api/queryKeys'

const base = (workspaceId: string) => `/api/v1/workspaces/${encodeURIComponent(workspaceId)}/assistant/conversations`

export function useAssistantStatus(workspaceId: string, enabled = true) {
  return useQuery({
    queryKey: queryKeys.assistant.status(workspaceId),
    queryFn: async () => (await getAssistantStatus({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })).data,
    enabled,
    staleTime: 60_000,
  })
}

export function useConversations(workspaceId: string, enabled = true) {
  return useQuery({
    queryKey: queryKeys.assistant.conversations(workspaceId),
    queryFn: async () =>
      (await listAssistantConversations({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })).data.conversations,
    enabled,
  })
}

/** A conversation with its saved messages. Not cached across visits: the chat owns the messages once open. */
export function useConversation(workspaceId: string, conversationId: string | null) {
  return useQuery({
    queryKey: queryKeys.assistant.conversation(workspaceId, conversationId ?? ''),
    queryFn: async () =>
      (await getAssistantConversation({ client: apiClient, path: { workspace_id: workspaceId, conversation_id: conversationId! }, throwOnError: true }))
        .data,
    enabled: conversationId !== null,
    staleTime: Infinity,
    gcTime: 0,
  })
}

export function useCreateConversation(workspaceId: string) {
  const client = useQueryClient()
  return useMutation({
    mutationFn: async () =>
      (await createAssistantConversation({ client: apiClient, path: { workspace_id: workspaceId }, body: {}, throwOnError: true })).data,
    onSuccess: () => client.invalidateQueries({ queryKey: queryKeys.assistant.conversations(workspaceId) }),
  })
}

export function useRenameConversation(workspaceId: string) {
  const client = useQueryClient()
  return useMutation({
    mutationFn: async ({ id, title }: { id: string; title: string }) =>
      (await renameAssistantConversation({ client: apiClient, path: { workspace_id: workspaceId, conversation_id: id }, body: { title }, throwOnError: true }))
        .data,
    onSuccess: () => client.invalidateQueries({ queryKey: queryKeys.assistant.conversations(workspaceId) }),
  })
}

export function useDeleteConversation(workspaceId: string) {
  const client = useQueryClient()
  return useMutation({
    mutationFn: async (id: string) => {
      await deleteAssistantConversation({ client: apiClient, path: { workspace_id: workspaceId, conversation_id: id }, throwOnError: true })
    },
    onSuccess: () => client.invalidateQueries({ queryKey: queryKeys.assistant.conversations(workspaceId) }),
  })
}

/** Stops the run. The open stream then ends with the run's last state. */
export async function cancelRun(workspaceId: string, conversationId: string): Promise<void> {
  await cancelAssistantRun({ client: apiClient, path: { workspace_id: workspaceId, conversation_id: conversationId }, throwOnError: true })
}

/** Undoes a write of a run. A refusal throws an Error with what the member reads. */
export async function undoCall(workspaceId: string, runId: string, toolCallId: string): Promise<void> {
  try {
    await undoAssistantCall({ client: apiClient, path: { workspace_id: workspaceId, run_id: runId, call_id: toolCallId }, throwOnError: true })
  } catch (error) {
    throw new Error(error instanceof ApiProblem && error.detail ? error.detail : 'Could not undo. Try again.')
  }
}

/** undoCall, then a refresh of the workspace's data: the stored receipt says Undone, the task or doc changed back. */
export function useUndoCall(workspaceId: string) {
  const client = useQueryClient()
  return useCallback(
    async (runId: string, toolCallId: string) => {
      await undoCall(workspaceId, runId, toolCallId)
      void client.invalidateQueries({ queryKey: queryKeys.workspace(workspaceId) })
    },
    [client, workspaceId],
  )
}

/** Uploads a file for the next message. A refusal throws an Error with what the member reads. */
export async function uploadFile(workspaceId: string, file: File): Promise<AssistantFile> {
  try {
    return (await uploadAssistantFile({ client: apiClient, path: { workspace_id: workspaceId }, body: { file }, throwOnError: true })).data
  } catch (error) {
    throw new Error(error instanceof ApiProblem && error.detail ? error.detail : 'Upload failed.')
  }
}

/**
 * The chat transport of one conversation. The server keeps the history: a send carries only the last message
 * (the person's new message, or the assistant message with their approvals and answers) and the page's context.
 * A reconnect asks for the run's stream, which replays the message and then follows the run.
 */
export function assistantTransport(workspaceId: string, conversationId: string, context: () => AssistantPageContext) {
  const api = `${base(workspaceId)}/${encodeURIComponent(conversationId)}`
  return new DefaultChatTransport<UIMessage>({
    api: `${api}/messages`,
    credentials: 'include',
    headers: { 'X-Orbit-Contract': CONTRACT_ID },
    // a continuation sends only the answered calls (requestMessage)
    prepareSendMessagesRequest: ({ messages }) => ({ body: { message: requestMessage(messages[messages.length - 1]), context: context() } }),
    prepareReconnectToStreamRequest: () => ({ api: `${api}/stream` }),
  })
}

/** The server's words for a refused request. The transport puts the response body in the error's message. */
export function problemMessage(error: Error | undefined): string | null {
  if (!error) return null
  try {
    const problem = JSON.parse(error.message) as { detail?: unknown; title?: unknown }
    if (typeof problem.detail === 'string' && problem.detail) return problem.detail
    if (typeof problem.title === 'string' && problem.title) return problem.title
  } catch {
    // a network error or a plain-text message
  }
  // fetch fails with the browser's own words when the server cannot be reached
  if (error instanceof TypeError && /failed to fetch|networkerror|load failed/i.test(error.message)) {
    return "Orbit can't be reached. Check your connection and try again."
  }
  return error.message || 'The assistant could not answer.'
}

/** What waits for the member in a chat conversation; the live `assistant` signal refreshes it. */
export function useChatPrompts(workspaceId: string, conversationId: string, enabled: boolean) {
  return useQuery({
    queryKey: queryKeys.assistant.chatPrompts(workspaceId, conversationId),
    queryFn: async () =>
      (await listAssistantChatPrompts({ client: apiClient, path: { workspace_id: workspaceId }, query: { conversation_id: conversationId }, throwOnError: true })).data
        .prompts as ChatPrompt[],
    enabled,
  })
}
