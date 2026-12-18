import { useIsGuest } from '@/features/workspaces/permissions'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { useAssistantStatus } from './api'

/** Whether the assistant can run here for this member: the panel, its button, ⌘J and @Orbit exist only then. */
export function useAssistantReady(): boolean {
  const { workspace } = useWorkspace()
  const guest = useIsGuest()
  return useAssistantStatus(workspace.id, !guest).data?.state === 'ready' && !guest
}
