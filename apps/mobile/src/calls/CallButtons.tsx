import { router } from 'expo-router'
import { Alert, Pressable } from 'react-native'

import { errorText } from '@orbit/calls/errors'

import type { ConversationRecord } from '../data/orbit'
import { useTheme } from '../theme'
import { IconButton, Text } from '../ui'
import { useCallsEnabled } from './enabled'
import { callStore, useCallStore } from './store'

/** Call buttons of a conversation header: Call and Video in a DM, "Join (n)" or Call in a channel. */
export function CallButtons({ conversation }: { conversation: ConversationRecord | undefined }) {
  const { colors } = useTheme()
  const call = useCallStore((state) => (conversation ? state.calls.calls[conversation.id] : undefined))
  const here = useCallStore((state) => state.active?.conversationId === conversation?.id && state.active?.state !== 'ended')
  const enabled = useCallsEnabled()
  if (!conversation || conversation.archived || here || !enabled) return null
  const start = (video: boolean) => {
    callStore
      .joinCall(conversation.id, { video })
      .then(() => router.push('/call'))
      .catch((error: unknown) => Alert.alert('The call could not start', errorText(error, 'Try again.')))
  }
  if (call && call.participants.length > 0) {
    return (
      <Pressable accessibilityRole="button" accessibilityLabel="Join call" onPress={() => start(false)} className="rounded-full bg-emerald-500 px-3 py-1.5">
        <Text className="text-xs font-noto-semibold" style={{ color: colors.background }}>{`Join (${call.participants.length})`}</Text>
      </Pressable>
    )
  }
  return (
    <>
      <IconButton icon="call" label="Start a voice call" size={32} iconSize={16} color={colors.mutedForeground} onPress={() => start(false)} />
      {conversation.kind === 'dm' ? <IconButton icon="video" label="Start a video call" size={32} iconSize={16} color={colors.mutedForeground} onPress={() => start(true)} /> : null}
    </>
  )
}
