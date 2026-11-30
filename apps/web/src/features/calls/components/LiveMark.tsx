import { Tip } from '@/components/common/Tip'
import { useChatPeople } from '@/features/chat/components/messages/people'
import { useCallStore } from '../store'
import { LiveWave } from './LiveWave'

/** The green wave and head count of a conversation with an open call, with the names in a tooltip. */
export function LiveMark({ conversationId }: { conversationId: string }) {
  const call = useCallStore((store) => store.calls.calls[conversationId])
  const people = useChatPeople()
  if (!call || call.participants.length === 0) return null
  const names = [...new Set(call.participants.map((participant) => people.byId.get(participant.user_id)?.name ?? 'Unknown'))]
  return (
    <Tip label={`In the call: ${names.join(', ')}`}>
      <span className="inline-flex items-center gap-1 text-[11px] font-semibold text-emerald-500" aria-label={`Call with ${names.length} ${names.length === 1 ? 'person' : 'people'}`}>
        <LiveWave />
        {call.participants.length}
      </span>
    </Tip>
  )
}
