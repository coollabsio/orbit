import { useRouter } from 'expo-router'
import { Pressable, View } from 'react-native'
import { useSafeAreaInsets } from 'react-native-safe-area-context'

import { useTheme } from '../theme'
import { Icon, Text } from '../ui'
import { callStore, useCallStore } from './store'

/** "In call" over every screen while the app is in a call; a tap opens the call. */
export function CallBar() {
  const active = useCallStore((state) => state.active)
  const router = useRouter()
  const insets = useSafeAreaInsets()
  const { colors } = useTheme()
  if (!active || active.state === 'ended') return null
  const people = active.call?.participants.length ?? 1
  return (
    <View pointerEvents="box-none" className="absolute inset-x-0 top-0 items-center" style={{ paddingTop: insets.top + 4 }}>
      <Pressable
        accessibilityRole="button"
        accessibilityLabel="Open the call"
        onPress={() => router.push('/call')}
        className="flex-row items-center gap-2 rounded-full bg-emerald-500 py-1.5 pr-1.5 pl-3"
      >
        <Icon name="call" size={14} color={colors.background} />
        <Text className="text-xs font-noto-semibold" style={{ color: colors.background }}>
          {active.state === 'joining' ? 'Joining…' : active.state === 'reconnecting' ? 'Reconnecting…' : `In call · ${people}`}
        </Text>
        <Pressable
          accessibilityRole="button"
          accessibilityLabel={active.local.muted ? 'Unmute' : 'Mute'}
          onPress={callStore.toggleMute}
          className="size-7 items-center justify-center rounded-full bg-black/15"
        >
          <Icon name={active.local.muted ? 'microphoneSlash' : 'microphone'} size={14} color={colors.background} />
        </Pressable>
        <Pressable
          accessibilityRole="button"
          accessibilityLabel="Leave call"
          onPress={() => void callStore.leaveCall()}
          className="size-7 items-center justify-center rounded-full bg-red-500"
        >
          <Icon name="phoneHangup" size={14} color={colors.primaryForeground} />
        </Pressable>
      </Pressable>
    </View>
  )
}
