import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  getAssistantInstanceSettings,
  getAssistantWorkspaceSettings,
  saveAssistantInstanceSettings,
  saveAssistantWorkspaceSettings,
  testAssistantInstanceModel,
  testAssistantWorkspaceModel,
} from '@orbit/api/generated/sdk.gen'
import type { AssistantInstanceBody, AssistantModelBody, AssistantWorkspaceBody } from '@orbit/api/generated/types.gen'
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
