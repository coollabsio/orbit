import { View } from 'react-native'

import { Text } from '../ui'
import { LiveWave } from './LiveWave'
import { useCallStore } from './store'

/** The web's `LiveMark`: the green wave and head count of a conversation with an open call. */
export function LiveMark({ conversationId }: { conversationId: string }) {
  const count = useCallStore((state) => state.calls.calls[conversationId]?.participants.length ?? 0)
  if (count === 0) return null
  return (
    <View accessible accessibilityLabel={`Call with ${count} ${count === 1 ? 'person' : 'people'}`} className="flex-row items-center gap-1">
      <LiveWave />
      <Text className="font-noto-semibold text-[11px] leading-[14px] text-emerald-500">{count}</Text>
    </View>
  )
}
