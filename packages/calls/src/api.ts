import type { createOrbitClient } from '@orbit/api/client'

type ApiClient = ReturnType<typeof createOrbitClient>
import {
  declineChatCall,
  chatCallHeartbeat,
  joinChatCall,
  leaveChatCall,
  listChatCallSignals,
  listChatCalls,
  sendChatCallSfuSignal,
  sendChatCallSignal,
  updateChatCallParticipant,
} from '@orbit/api/generated/sdk.gen'
import type { CallApi, CallJoin, CallSignalView, CallView } from './types'

/** The call routes of one workspace, as `CallSession` uses them. */
export function createCallApi(client: ApiClient, workspaceId: string): CallApi & { list(): Promise<CallView[]>; decline(callId: string): Promise<void> } {
  const base = { client, throwOnError: true as const }
  return {
    async join(conversationId, body) {
      const { data } = await joinChatCall({ ...base, path: { workspace_id: workspaceId, conversation_id: conversationId }, body })
      return data.result as unknown as CallJoin
    },
    async leave(callId, participantId) {
      await leaveChatCall({ ...base, path: { workspace_id: workspaceId, call_id: callId }, body: { participant_id: participantId } })
    },
    async patch(callId, participantId, flags) {
      await updateChatCallParticipant({ ...base, path: { workspace_id: workspaceId, call_id: callId, participant_id: participantId }, body: flags })
    },
    async heartbeat(callId, participantId) {
      await chatCallHeartbeat({ ...base, path: { workspace_id: workspaceId, call_id: callId, participant_id: participantId } })
    },
    async signal(callId, body) {
      await sendChatCallSignal({ ...base, path: { workspace_id: workspaceId, call_id: callId }, body })
    },
    async sfuSignal(callId, body) {
      await sendChatCallSfuSignal({ ...base, path: { workspace_id: workspaceId, call_id: callId }, body })
    },
    async signals(callId, participantId, after) {
      const { data } = await listChatCallSignals({ ...base, path: { workspace_id: workspaceId, call_id: callId }, query: { participant_id: participantId, after } })
      return data as unknown as CallSignalView[]
    },
    async list() {
      const { data } = await listChatCalls({ ...base, path: { workspace_id: workspaceId } })
      return data as unknown as CallView[]
    },
    async decline(callId) {
      await declineChatCall({ ...base, path: { workspace_id: workspaceId, call_id: callId } })
    },
  }
}
