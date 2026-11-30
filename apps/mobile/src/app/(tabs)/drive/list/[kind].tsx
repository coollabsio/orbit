import { useLocalSearchParams } from 'expo-router'
import { useEffect, useRef, useState } from 'react'
import { View } from 'react-native'

import { DriveBrowser } from '../../../../components/drive/DriveBrowser'
import { parseListKind } from '../../../../drive/browse'
import { useDrives } from '../../../../hooks/drive'
import { useTheme } from '../../../../theme'
import { EmptyState, ErrorView, Icon, IconButton, LoadingView } from '../../../../ui'
import { TextInput } from '../../../../ui/scaled'

/** The views of Drive: shared, recent, starred, a drive's trash (`driveId`; My Drive's without it) and search (`q`). */
export default function DriveListScreen() {
  const params = useLocalSearchParams<{ kind: string; driveId?: string; q?: string }>()
  const kind = parseListKind(params.kind)
  if (!kind) return <EmptyState icon="folder" title="Not found" description="This Drive view does not exist." />
  if (kind === 'search') return <SearchScreen initial={params.q ?? ''} />
  if (kind === 'trash') return <TrashScreen driveId={params.driveId} />
  return <DriveBrowser key={kind} source={{ kind }} />
}

function TrashScreen({ driveId }: { driveId?: string }) {
  const drives = useDrives(!driveId)
  const personal = drives.data?.find((drive) => drive.kind === 'personal')?.id
  const id = driveId ?? personal
  if (!id) {
    if (drives.isError) return <ErrorView error={drives.error} onRetry={() => void drives.refetch()} />
    return drives.isPending ? <LoadingView /> : <EmptyState icon="folder" title="Drive unavailable" description="Your drive could not be loaded." />
  }
  return <DriveBrowser key={id} source={{ kind: 'trash', driveId: id }} />
}

function SearchScreen({ initial }: { initial: string }) {
  const { colors, scheme } = useTheme()
  const [typed, setTyped] = useState(initial)
  // the query settles a moment after the last key, like the web's search
  const [q, setQ] = useState(initial.trim())
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined)
  useEffect(() => () => clearTimeout(timer.current), [])
  const change = (text: string) => {
    setTyped(text)
    clearTimeout(timer.current)
    timer.current = setTimeout(() => setQ(text.trim()), 250)
  }
  return (
    <DriveBrowser
      source={{ kind: 'search', q }}
      header={
        <View className="mx-3 mb-2 h-8 flex-row items-center gap-2 rounded-lg border border-input pl-2.5 pr-1 dark:bg-input/30">
          <Icon name="search" size={14} color={colors.mutedForeground} />
          <TextInput
            value={typed}
            onChangeText={change}
            placeholder="Search Drive"
            placeholderTextColor={colors.mutedForeground}
            selectionColor={colors.primary}
            keyboardAppearance={scheme}
            returnKeyType="search"
            autoCapitalize="none"
            autoCorrect={false}
            autoFocus={!initial}
            accessibilityLabel="Search Drive"
            className="h-8 min-w-0 flex-1 py-0 font-noto text-[16px] text-foreground"
          />
          {typed ? <IconButton icon="close" label="Clear the search" onPress={() => change('')} /> : null}
        </View>
      }
    />
  )
}
