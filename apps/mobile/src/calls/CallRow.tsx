import { router } from 'expo-router'
import { Alert, Pressable, View } from 'react-native'
import { errorText } from '@orbit/calls/errors'
import { callRowText } from '@orbit/calls/state'
import type { CallSummary } from '@orbit/calls/types'

import { useTheme } from '../theme'
import { Icon, Text } from '../ui'
import { useCallsEnabled } from './enabled'
import { callStore, useCallStore } from './store'

/** The chat row of a call (the web's `CallRow`): "Ada started a call · Join" while it is open, then how it went. */
export function CallRow({ conversationId, summary, author, time }: { conversationId: string; summary: CallSummary; author: string; time: string }) {
  const { colors } = useTheme()
  const { text, live } = callRowText(summary)
  const here = useCallStore((state) => state.active?.callId === summary.call_id)
  const enabled = useCallsEnabled()
  return (
    <View className={`mx-4 my-1 flex-row items-center gap-2 rounded-lg border px-3 py-2 ${live ? 'border-emerald-500/25 bg-emerald-500/10' : 'border-border bg-muted/30'}`}>
      <Icon name={summary.missed ? 'callSlash' : 'call'} size={16} color={summary.missed ? colors.destructive : colors.mutedForeground} />
      <Text numberOfLines={1} className="shrink text-[13px]">
        {live || summary.missed ? <Text className="font-noto-medium text-[13px]">{author} </Text> : null}
        <Text className="text-[13px] text-muted-foreground">{summary.missed ? `· ${text}` : text}</Text>
      </Text>
      <Text className="text-[12px] text-muted-foreground">{time}</Text>
      {live && !here && enabled ? (
        <Pressable
          accessibilityRole="button"
          accessibilityLabel="Join call"
          onPress={() => void callStore.joinCall(conversationId, { video: false }).then(() => router.push('/call')).catch((error: unknown) => Alert.alert('The call could not start', errorText(error, 'Try again.')))}
          className="ml-auto rounded-md bg-emerald-500 px-2.5 py-1"
        >
          <Text className="text-xs font-noto-semibold" style={{ color: colors.background }}>Join</Text>
        </Pressable>
      ) : null}
    </View>
  )
}
