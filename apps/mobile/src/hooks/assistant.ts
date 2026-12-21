/** The assistant's queries and writes, over `data/assistant-api.ts`, with the web's keys and refreshes. */
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { router } from 'expo-router'

import * as assistant from '../data/assistant-api'
import { isGuestRole } from '../data/guest'
import { useOrbit } from '../orbit-context'

const { assistantKeys } = assistant

export function useAssistantStatus(enabled = true) {
  const { client, workspaceId } = useOrbit()
  return useQuery({ queryKey: assistantKeys.status(workspaceId), queryFn: () => assistant.assistantStatus(client, workspaceId), enabled, staleTime: 60_000 })
}

/** Whether the assistant can run here for this member: its button and screen exist only then. */
/** Opens the assistant screen; `from` (a path, with the list it shows) is its page context. */
export function openAssistant(from: string): void {
  router.push({ pathname: '/assistant', params: { from } })
}

export function useAssistantReady(): boolean {
  const { workspace } = useOrbit()
  const guest = isGuestRole(workspace.role)
  return useAssistantStatus(!guest).data?.state === 'ready' && !guest
}

export function useConversations(enabled = true) {
  const { client, workspaceId } = useOrbit()
  return useQuery({ queryKey: assistantKeys.conversations(workspaceId), queryFn: () => assistant.conversations(client, workspaceId), enabled })
}

/** A conversation with its saved messages. Not cached across visits: the chat owns the messages once open. */
export function useConversation(id: string | null) {
  const { client, workspaceId } = useOrbit()
  return useQuery({
    queryKey: assistantKeys.conversation(workspaceId, id ?? ''),
    queryFn: () => assistant.conversation(client, workspaceId, id!),
    enabled: id !== null,
    staleTime: Infinity,
    gcTime: 0,
  })
}

export function useCreateConversation() {
  const { client, workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: () => assistant.createConversation(client, workspaceId),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: assistantKeys.conversations(workspaceId) }),
  })
}

export function useDeleteConversation() {
  const { client, workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => assistant.deleteConversation(client, workspaceId, id),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: assistantKeys.conversations(workspaceId) }),
  })
}

export function useWorkspaceAI(enabled = true) {
  const { client, workspaceId } = useOrbit()
  return useQuery({ queryKey: assistantKeys.settings(workspaceId), queryFn: () => assistant.workspaceAI(client, workspaceId), enabled })
}

export function useSaveWorkspaceAI() {
  const { client, workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (body: Parameters<typeof assistant.saveWorkspaceAI>[2]) => assistant.saveWorkspaceAI(client, workspaceId, body),
    onSuccess: (data) => {
      queryClient.setQueryData(assistantKeys.settings(workspaceId), data)
      void queryClient.invalidateQueries({ queryKey: assistantKeys.status(workspaceId) })
    },
  })
}

export function useTestWorkspaceAI() {
  const { client, workspaceId } = useOrbit()
  return useMutation({ mutationFn: (body: assistant.AssistantModelBody) => assistant.testWorkspaceAI(client, workspaceId, body) })
}

export function useInstanceAI() {
  const { client } = useOrbit()
  return useQuery({ queryKey: assistantKeys.instance, queryFn: () => assistant.instanceAI(client) })
}

export function useSaveInstanceAI() {
  const { client } = useOrbit()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (body: Parameters<typeof assistant.saveInstanceAI>[1]) => assistant.saveInstanceAI(client, body),
    onSuccess: (data) => {
      queryClient.setQueryData(assistantKeys.instance, data)
      // every workspace's status may change
      void queryClient.invalidateQueries({ predicate: (query) => query.queryKey[0] === 'assistant' && query.queryKey[2] === 'status' })
    },
  })
}

export function useTestInstanceAI() {
  const { client } = useOrbit()
  return useMutation({ mutationFn: (body: assistant.AssistantModelBody) => assistant.testInstanceAI(client, body) })
}

/** The member's own memories here (Account → Assistant). */
export function useMemories() {
  const { client, workspaceId } = useOrbit()
  return useQuery({ queryKey: assistantKeys.memories(workspaceId), queryFn: () => assistant.memories(client, workspaceId) })
}

/** Add, edit, delete and clear memories; each refreshes the list. */
export function useMemoryWrites() {
  const { client, workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  const onSuccess = () => queryClient.invalidateQueries({ queryKey: assistantKeys.memories(workspaceId) })
  return {
    add: useMutation({ mutationFn: (content: string) => assistant.addMemory(client, workspaceId, content), onSuccess }),
    edit: useMutation({ mutationFn: ({ id, content }: { id: string; content: string }) => assistant.editMemory(client, workspaceId, id, content), onSuccess }),
    remove: useMutation({ mutationFn: (id: string) => assistant.deleteMemory(client, workspaceId, id), onSuccess }),
    clear: useMutation({ mutationFn: () => assistant.clearMemories(client, workspaceId), onSuccess }),
  }
}

/** The member's own automations here (Account → Assistant → Automations). */
export function useAutomations() {
  const { client, workspaceId } = useOrbit()
  return useQuery({ queryKey: assistantKeys.automations(workspaceId), queryFn: () => assistant.automations(client, workspaceId) })
}

/** The latest runs of one automation; loaded while its history is open. */
export function useAutomationRuns(id: string | null) {
  const { client, workspaceId } = useOrbit()
  return useQuery({
    queryKey: assistantKeys.automationRuns(workspaceId, id ?? ''),
    queryFn: () => assistant.automationRuns(client, workspaceId, id ?? ''),
    enabled: id !== null,
  })
}

/** Create, change, delete and run automations; each refreshes the list, and a run its history and the conversations. */
export function useAutomationWrites() {
  const { client, workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  const onSuccess = () => queryClient.invalidateQueries({ queryKey: assistantKeys.automations(workspaceId) })
  return {
    create: useMutation({ mutationFn: (body: assistant.AssistantAutomationBody) => assistant.createAutomation(client, workspaceId, body), onSuccess }),
    update: useMutation({
      mutationFn: ({ id, body }: { id: string; body: assistant.AssistantAutomationBody }) => assistant.updateAutomation(client, workspaceId, id, body),
      onSuccess,
    }),
    remove: useMutation({ mutationFn: (id: string) => assistant.deleteAutomation(client, workspaceId, id), onSuccess }),
    run: useMutation({
      mutationFn: (id: string) => assistant.runAutomation(client, workspaceId, id),
      onSuccess: (_started, id) => {
        void onSuccess()
        void queryClient.invalidateQueries({ queryKey: assistantKeys.automationRuns(workspaceId, id) })
        void queryClient.invalidateQueries({ queryKey: assistantKeys.conversations(workspaceId) })
      },
    }),
  }
}

export function useAssistantPreferences() {
  const { client, workspaceId } = useOrbit()
  return useQuery({ queryKey: assistantKeys.preferences(workspaceId), queryFn: () => assistant.preferences(client, workspaceId) })
}

export function useSaveAssistantPreferences() {
  const { client, workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (body: assistant.AssistantPreferences) => assistant.savePreferences(client, workspaceId, body),
    onSuccess: (data) => queryClient.setQueryData(assistantKeys.preferences(workspaceId), data),
  })
}

export function useAssistantUsage(enabled = true) {
  const { client, workspaceId } = useOrbit()
  return useQuery({ queryKey: assistantKeys.usage(workspaceId), queryFn: () => assistant.usage(client, workspaceId), enabled })
}

/** An installation admin's monthly limit for a workspace: `target`, or the open one. */
export function useSaveWorkspaceLimit(target?: string) {
  const { client, workspaceId: open } = useOrbit()
  const workspaceId = target ?? open
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (limit: number | null) => assistant.saveWorkspaceLimit(client, workspaceId, limit),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: assistantKeys.usage(workspaceId) })
      void queryClient.invalidateQueries({ queryKey: assistantKeys.status(workspaceId) })
      void queryClient.invalidateQueries({ queryKey: assistantKeys.workspaceLimits })
    },
  })
}

/** Admin → AI: every workspace's messages on the instance model this month, with its own limit. */
export function useWorkspaceLimits() {
  const { client } = useOrbit()
  return useQuery({ queryKey: assistantKeys.workspaceLimits, queryFn: () => assistant.workspaceLimits(client) })
}
