import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  clearAssistantMemories,
  createAssistantAutomation,
  createAssistantMemory,
  deleteAssistantAutomation,
  deleteAssistantMemory,
  listAssistantAutomationRuns,
  listAssistantAutomations,
  runAssistantAutomation,
  updateAssistantAutomation,
  getAssistantInstanceSettings,
  getAssistantPreferences,
  getAssistantUsage,
  listAssistantWorkspaceLimits,
  listAssistantMemories,
  saveAssistantPreferences,
  saveAssistantWorkspaceLimit,
  updateAssistantMemory,
  getAssistantWorkspaceSettings,
  saveAssistantInstanceSettings,
  saveAssistantWorkspaceSettings,
  testAssistantInstanceModel,
  testAssistantWorkspaceModel,
} from '@orbit/api/generated/sdk.gen'
import type {
  AssistantAutomationBody,
  AssistantInstanceBody,
  AssistantModelBody,
  AssistantPreferences,
  AssistantWorkspaceBody,
} from '@orbit/api/generated/types.gen'
import { apiClient } from '@/api/client'
import { queryKeys } from '@/api/queryKeys'

export function useInstanceAI() {
  return useQuery({
    queryKey: queryKeys.assistant.instance,
    queryFn: async () => (await getAssistantInstanceSettings({ client: apiClient, throwOnError: true })).data,
  })
}

export function useSaveInstanceAI() {
  const client = useQueryClient()
  return useMutation({
    mutationFn: async (body: AssistantInstanceBody) => (await saveAssistantInstanceSettings({ client: apiClient, body, throwOnError: true })).data,
    onSuccess: (data) => {
      client.setQueryData(queryKeys.assistant.instance, data)
      // every workspace's status may change
      void client.invalidateQueries({ predicate: (query) => query.queryKey.includes('assistant') && query.queryKey.includes('status') })
    },
  })
}

export function useTestInstanceAI() {
  return useMutation({
    mutationFn: async (body: AssistantModelBody) => (await testAssistantInstanceModel({ client: apiClient, body, throwOnError: true })).data,
  })
}

export function useWorkspaceAI(workspaceId: string, enabled = true) {
  return useQuery({
    queryKey: queryKeys.assistant.settings(workspaceId),
    queryFn: async () => (await getAssistantWorkspaceSettings({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })).data,
    enabled,
  })
}

export function useSaveWorkspaceAI(workspaceId: string) {
  const client = useQueryClient()
  return useMutation({
    mutationFn: async (body: AssistantWorkspaceBody) =>
      (await saveAssistantWorkspaceSettings({ client: apiClient, path: { workspace_id: workspaceId }, body, throwOnError: true })).data,
    onSuccess: (data) => {
      client.setQueryData(queryKeys.assistant.settings(workspaceId), data)
      void client.invalidateQueries({ queryKey: queryKeys.assistant.status(workspaceId) })
    },
  })
}

export function useTestWorkspaceAI(workspaceId: string) {
  return useMutation({
    mutationFn: async (body: AssistantModelBody) =>
      (await testAssistantWorkspaceModel({ client: apiClient, path: { workspace_id: workspaceId }, body, throwOnError: true })).data,
  })
}

/** The member's own memories in this workspace (Account → Assistant). */
export function useAssistantMemories(workspaceId: string) {
  return useQuery({
    queryKey: queryKeys.assistant.memories(workspaceId),
    queryFn: async () => (await listAssistantMemories({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })).data,
  })
}

/** Add, edit, delete and clear memories; each refreshes the list. */
export function useMemoryWrites(workspaceId: string) {
  const client = useQueryClient()
  const path = { workspace_id: workspaceId }
  const onSuccess = () => client.invalidateQueries({ queryKey: queryKeys.assistant.memories(workspaceId) })
  return {
    add: useMutation({ mutationFn: async (content: string) => (await createAssistantMemory({ client: apiClient, path, body: { content }, throwOnError: true })).data, onSuccess }),
    edit: useMutation({
      mutationFn: async ({ id, content }: { id: string; content: string }) =>
        (await updateAssistantMemory({ client: apiClient, path: { ...path, memory_id: id }, body: { content }, throwOnError: true })).data,
      onSuccess,
    }),
    remove: useMutation({ mutationFn: async (id: string) => { await deleteAssistantMemory({ client: apiClient, path: { ...path, memory_id: id }, throwOnError: true }) }, onSuccess }),
    clear: useMutation({ mutationFn: async () => { await clearAssistantMemories({ client: apiClient, path, throwOnError: true }) }, onSuccess }),
  }
}

export function useAssistantPreferences(workspaceId: string) {
  return useQuery({
    queryKey: queryKeys.assistant.preferences(workspaceId),
    queryFn: async () => (await getAssistantPreferences({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })).data,
  })
}

export function useSaveAssistantPreferences(workspaceId: string) {
  const client = useQueryClient()
  return useMutation({
    mutationFn: async (body: AssistantPreferences) => (await saveAssistantPreferences({ client: apiClient, path: { workspace_id: workspaceId }, body, throwOnError: true })).data,
    onSuccess: (data) => client.setQueryData(queryKeys.assistant.preferences(workspaceId), data),
  })
}

/** This month's messages and tokens per member, with the limits (Workspace settings → AI). */
export function useAssistantUsage(workspaceId: string, enabled = true) {
  return useQuery({
    queryKey: queryKeys.assistant.usage(workspaceId),
    queryFn: async () => (await getAssistantUsage({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })).data,
    enabled,
  })
}

/** An installation admin's monthly limit for the workspace; null uses the instance's. */
export function useSaveWorkspaceLimit(workspaceId: string) {
  const client = useQueryClient()
  return useMutation({
    mutationFn: async (limit: number | null) =>
      (await saveAssistantWorkspaceLimit({ client: apiClient, path: { workspace_id: workspaceId }, body: { runs_per_month_override: limit }, throwOnError: true })).data,
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: queryKeys.assistant.usage(workspaceId) })
      void client.invalidateQueries({ queryKey: queryKeys.assistant.status(workspaceId) })
      void client.invalidateQueries({ queryKey: queryKeys.assistant.workspaceLimits })
    },
  })
}

/** Admin → AI: every workspace's messages on the instance model this month, the busiest first, with its own limit. */
export function useWorkspaceLimits() {
  return useQuery({
    queryKey: queryKeys.assistant.workspaceLimits,
    queryFn: async () => (await listAssistantWorkspaceLimits({ client: apiClient, throwOnError: true })).data,
  })
}

/** The caller's automations (Account → Assistant → Automations). */
export function useAssistantAutomations(workspaceId: string) {
  return useQuery({
    queryKey: queryKeys.assistant.automations(workspaceId),
    queryFn: async () => (await listAssistantAutomations({ client: apiClient, path: { workspace_id: workspaceId }, throwOnError: true })).data,
  })
}

/** The latest runs of one automation, newest first; loaded while its history is open. */
export function useAutomationRuns(workspaceId: string, automationId: string | null) {
  return useQuery({
    queryKey: queryKeys.assistant.automationRuns(workspaceId, automationId ?? ''),
    queryFn: async () =>
      (await listAssistantAutomationRuns({ client: apiClient, path: { workspace_id: workspaceId, automation_id: automationId ?? '' }, throwOnError: true }))
        .data,
    enabled: automationId !== null,
  })
}

/** Create, change, delete and run automations; each refreshes the list. */
export function useAutomationWrites(workspaceId: string) {
  const client = useQueryClient()
  const path = { workspace_id: workspaceId }
  const onSuccess = () => client.invalidateQueries({ queryKey: queryKeys.assistant.automations(workspaceId) })
  return {
    create: useMutation({
      mutationFn: async (body: AssistantAutomationBody) => (await createAssistantAutomation({ client: apiClient, path, body, throwOnError: true })).data,
      onSuccess,
    }),
    update: useMutation({
      mutationFn: async ({ id, body }: { id: string; body: AssistantAutomationBody }) =>
        (await updateAssistantAutomation({ client: apiClient, path: { ...path, automation_id: id }, body, throwOnError: true })).data,
      onSuccess,
    }),
    remove: useMutation({
      mutationFn: async (id: string) => {
        await deleteAssistantAutomation({ client: apiClient, path: { ...path, automation_id: id }, throwOnError: true })
      },
      onSuccess,
    }),
    run: useMutation({
      mutationFn: async (id: string) => (await runAssistantAutomation({ client: apiClient, path: { ...path, automation_id: id }, throwOnError: true })).data,
      onSuccess: (_data, id) => {
        void onSuccess()
        void client.invalidateQueries({ queryKey: queryKeys.assistant.automationRuns(workspaceId, id) })
        void client.invalidateQueries({ queryKey: queryKeys.assistant.conversations(workspaceId) })
      },
    }),
  }
}
