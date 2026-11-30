import { useRouter } from 'expo-router'
import { Alert, Pressable, View } from 'react-native'
import { errorText } from '@orbit/calls/errors'

import { Avatar, Icon, Text } from '../ui'
import { useTheme } from '../theme'
import { usePerson } from './people'
import { callStore, ringsInApp, useCallStore } from './store'

/** An incoming DM call: the caller, Decline, Video and Audio. The ringtone (with vibration) plays from the store. */
export function RingOverlay({ decline }: { decline: (callId: string) => Promise<void> }) {
  const ringing = useCallStore((state) => state.calls.ringing)
  const person = usePerson()
  const router = useRouter()
  const { colors } = useTheme()
  // The system call screen rings for the others.
  const first = Object.values(ringing).find(ringsInApp)
  if (!first) return null
  const caller = person(first.from)
  const answer = (video: boolean) => {
    void callStore.acceptRing(first.call.id, { video }).catch((error: unknown) => Alert.alert('The call could not start', errorText(error, 'Try again.')))
    router.push('/call')
  }
  return (
    <View className="absolute inset-0 items-center justify-center bg-black/70 px-8">
      <View className="w-full items-center gap-4 rounded-3xl bg-card p-6">
        <Avatar id={caller.id} name={caller.name} url={caller.url} size={72} />
        <View className="items-center gap-1">
          <Text className="text-lg font-noto-semibold">{caller.name}</Text>
          <Text className="text-sm text-muted-foreground">is calling you…</Text>
        </View>
        <View className="w-full flex-row gap-3">
          <RingButton label="Decline" icon="callSlash" className="bg-red-500" color={colors.primaryForeground} onPress={() => void callStore.declineRing(first.call.id, decline)} />
          <RingButton label="Video" icon="video" className="bg-muted" color={colors.foreground} onPress={() => answer(true)} />
          <RingButton label="Audio" icon="call" className="bg-emerald-500" color={colors.primaryForeground} onPress={() => answer(false)} />
        </View>
      </View>
    </View>
  )
}

function RingButton({ label, icon, className, color, onPress }: { label: string; icon: 'callSlash' | 'video' | 'call'; className: string; color: string; onPress: () => void }) {
  return (
    <Pressable accessibilityRole="button" accessibilityLabel={label} onPress={onPress} className={`flex-1 items-center gap-1 rounded-2xl py-3 ${className}`}>
      <Icon name={icon} size={22} color={color} />
      <Text className="text-xs font-noto-semibold" style={{ color }}>{label}</Text>
    </Pressable>
  )
}
