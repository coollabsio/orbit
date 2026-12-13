import { useRouter } from 'expo-router'
import { useEffect, useState } from 'react'
import { Pressable, ScrollView, View } from 'react-native'
import { RTCView } from 'react-native-webrtc'
import { useSafeAreaInsets } from 'react-native-safe-area-context'
import type { CallParticipant } from '@orbit/calls/types'

import { setSpeaker, useCallStore, callStore } from '../calls/store'
import { usePerson } from '../calls/people'
import { palettes } from '../theme'
import { Avatar, Icon, type IconName, Text } from '../ui'

/** The call screen is always dark (video on black): it uses the dark palette whatever the app's scheme. */
const dark = palettes.dark

type Streamish = { toURL(): string }
const url = (stream: MediaStream | null | undefined) => (stream ? (stream as unknown as Streamish).toURL() : null)

/** The call, full screen: a screen share large, the people in tiles, and the controls. */
export default function CallScreen() {
  const active = useCallStore((state) => state.active)
  const router = useRouter()
  const insets = useSafeAreaInsets()
  const person = usePerson({ inCall: true })
  const [speaker, setSpeakerOn] = useState(false)
  useEffect(() => {
    if (!active || active.state === 'ended') router.back()
  }, [active, router])
  // The call screen shows video: through the SFU, this asks for it.
  useEffect(() => {
    callStore.setExpanded(true)
    return () => callStore.setExpanded(false)
  }, [])
  if (!active || active.state === 'ended') return null
  const participants = active.call?.participants ?? []
  const sharer = participants.find((participant) => participant.id !== active.participantId && participant.screen && active.remote[participant.id]?.screen)
  const screen = sharer ? url(active.remote[sharer.id]?.screen) : null
  const toggleSpeaker = () => {
    setSpeaker(!speaker)
    setSpeakerOn(!speaker)
  }
  return (
    <View className="flex-1 bg-neutral-950" style={{ paddingTop: insets.top, paddingBottom: insets.bottom + 8 }}>
      <View className="flex-row items-center px-4 py-2">
        <Pressable accessibilityRole="button" accessibilityLabel="Back" onPress={() => router.back()} className="size-9 items-center justify-center">
          <Icon name="chevronDown" size={22} color={dark.foreground} />
        </Pressable>
        <View className="flex-1 flex-row items-center justify-center gap-2">
          <Text className="shrink text-center font-noto-semibold" numberOfLines={1} style={{ color: dark.foreground }}>
            {active.state === 'joining' ? 'Joining…' : active.state === 'reconnecting' ? 'Reconnecting…' : `${participants.length} in call · ${active.level === 'good' ? 'Good' : active.level === 'weak' ? 'Weak' : 'Bad'} · ${active.call?.route === 'sfu' ? 'Relay' : 'P2P'}`}
          </Text>
          {/* Calls are in beta */}
          <View className="rounded-full border px-1.5" style={{ borderColor: dark.mutedForeground }}>
            <Text className="text-[10px] font-noto-medium uppercase" style={{ color: dark.mutedForeground }}>Beta</Text>
          </View>
        </View>
        <View className="size-9" />
      </View>
      {screen ? (
        <View className="mx-3 mb-3 aspect-video overflow-hidden rounded-2xl bg-black">
          <RTCView streamURL={screen} objectFit="contain" style={{ flex: 1 }} />
        </View>
      ) : null}
      <ScrollView contentContainerClassName="flex-row flex-wrap gap-3 px-3">
        {participants.map((participant) => (
          <Tile key={participant.id} participant={participant} self={participant.id === active.participantId} name={person(participant.user_id).name} avatar={person(participant.user_id)} camera={participant.id === active.participantId ? url(active.local.cameraStream) : participant.camera ? url(active.remote[participant.id]?.main) : null} speaking={active.speaking.includes(participant.id)} />
        ))}
      </ScrollView>
      <View className="flex-row justify-center gap-3 px-4 pt-3">
        <Control label={active.local.muted ? 'Unmute' : 'Mute'} icon={active.local.muted ? 'microphoneSlash' : 'microphone'} on={active.local.muted} onPress={callStore.toggleMute} />
        <Control label={speaker ? 'Use earpiece' : 'Use speaker'} icon="speaker" on={speaker} onPress={toggleSpeaker} />
        <Control label={active.local.camera ? 'Turn camera off' : 'Turn camera on'} icon={active.local.camera ? 'video' : 'videoSlash'} on={active.local.camera} onPress={callStore.toggleCamera} />
        <Control label="Deafen" icon="headphones" on={active.local.deafened} onPress={callStore.toggleDeafen} />
        <Pressable accessibilityRole="button" accessibilityLabel="Leave call" onPress={() => void callStore.leaveCall()} className="size-14 items-center justify-center rounded-full bg-red-500">
          <Icon name="phoneHangup" size={24} color={dark.foreground} />
        </Pressable>
      </View>
    </View>
  )
}

function Tile({ participant, self, name, avatar, camera, speaking }: { participant: CallParticipant; self: boolean; name: string; avatar: { id: string; name: string; url?: string | null }; camera: string | null; speaking: boolean }) {
  return (
    <View className={`w-[47%] aspect-[3/4] items-center justify-center overflow-hidden rounded-2xl border-2 bg-neutral-800 ${speaking ? 'border-emerald-500' : 'border-transparent'}`}>
      {camera ? <RTCView streamURL={camera} objectFit="cover" mirror={self} style={{ position: 'absolute', top: 0, left: 0, right: 0, bottom: 0 }} /> : <Avatar id={avatar.id} name={avatar.name} url={avatar.url} size={64} />}
      <View className="absolute bottom-2 left-2 flex-row items-center gap-1 rounded-md bg-black/60 px-2 py-0.5">
        {participant.muted ? <Icon name="microphoneSlash" size={12} color={dark.destructive} /> : null}
        <Text className="text-xs" style={{ color: dark.foreground }}>{self ? `${name} (you)` : name}</Text>
      </View>
    </View>
  )
}

function Control({ label, icon, on, onPress }: { label: string; icon: IconName; on: boolean; onPress: () => void }) {
  return (
    <Pressable accessibilityRole="button" accessibilityLabel={label} accessibilityState={{ selected: on }} onPress={onPress} className={`size-14 items-center justify-center rounded-full ${on ? 'bg-white' : 'bg-white/15'}`}>
      <Icon name={icon} size={22} color={on ? dark.background : dark.foreground} />
    </Pressable>
  )
}
