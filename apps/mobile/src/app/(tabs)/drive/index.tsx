import { router } from 'expo-router'
import { useState } from 'react'
import { ScrollView, View } from 'react-native'

import { UploadBar } from '../../../components/drive/UploadBar'
import { PromptDialog, type PromptRequest } from '../../../components/settings/Dialog'
import { listHref } from '../../../drive/browse'
import { useCreateDrive, useDrives } from '../../../hooks/drive'
import { alpha, useTheme } from '../../../theme'
import { Button, ErrorView, HeaderTitle, Icon, type IconName, IconButton, ListRow, LoadingView, PaneHeader, PullRefresh, SafeAreaView, Text } from '../../../ui'
import { TextInput } from '../../../ui/scaled'

/**
 * The web's Drive sidebar as the Drive tab: My Drive, Shared with me, Recent, Starred, Trash, then the shared drives
 * with a New shared drive action, and a search field.
 */
export default function DriveScreen() {
  const { colors, scheme } = useTheme()
  const drives = useDrives()
  const create = useCreateDrive()
  const [typed, setTyped] = useState('')
  const [prompt, setPrompt] = useState<PromptRequest | null>(null)
  const muted = alpha(colors.mutedForeground, 0.7)
  const personal = drives.data?.find((drive) => drive.kind === 'personal')
  const shared = (drives.data ?? []).filter((drive) => drive.kind === 'shared')
  const search = () => {
    const q = typed.trim()
    if (q) router.push(`/drive/list/search?q=${encodeURIComponent(q)}`)
  }
  const newDrive = () =>
    setPrompt({
      title: 'New shared drive',
      label: 'Drive name',
      placeholder: 'Drive name',
      confirmLabel: 'Create drive',
      onSubmit: async (name) => {
        const drive = await create.mutateAsync({ name })
        router.push(`/drive/${drive.id}`)
      },
    })
  const row = (title: string, icon: IconName, onPress: () => void, emoji?: string | null) => (
    <ListRow key={title} title={title} leading={emoji ? <Text numberOfLines={1} className="min-w-[18px] max-w-14 text-center text-[16px]">{emoji}</Text> : <Icon name={icon} size={18} color={colors.primary} />} trailing={<Icon name="chevronRight" size={14} color={muted} />} onPress={onPress} />
  )

  return (
    <SafeAreaView edges={['left', 'right']} className="flex-1 bg-background">
      <PaneHeader className="min-h-12 px-3">
        <HeaderTitle>Drive</HeaderTitle>
        <View className="flex-1" />
        <IconButton icon="plus" label="New shared drive" color={muted} onPress={newDrive} />
      </PaneHeader>
      <View className="border-b border-border px-3 py-2">
        <View className="h-8 flex-row items-center gap-2 rounded-lg border border-input pl-2.5 pr-1 dark:bg-input/30">
          <Icon name="search" size={14} color={colors.mutedForeground} />
          <TextInput
            value={typed}
            onChangeText={setTyped}
            onSubmitEditing={search}
            placeholder="Search Drive"
            placeholderTextColor={colors.mutedForeground}
            selectionColor={colors.primary}
            keyboardAppearance={scheme}
            returnKeyType="search"
            autoCapitalize="none"
            autoCorrect={false}
            accessibilityLabel="Search Drive"
            className="h-8 min-w-0 flex-1 py-0 font-noto text-[16px] text-foreground"
          />
          {typed ? <IconButton icon="close" label="Clear the search" onPress={() => setTyped('')} /> : null}
        </View>
      </View>
      {!drives.data ? (
        drives.isError ? (
          <ErrorView error={drives.error} onRetry={() => void drives.refetch()} />
        ) : (
          <LoadingView />
        )
      ) : (
        <ScrollView refreshControl={<PullRefresh onRefresh={() => drives.refetch()} />} contentContainerClassName="pb-4">
          {personal ? row('My Drive', 'folderCloud', () => router.push(`/drive/${personal.id}`)) : null}
          {row('Shared with me', 'people', () => router.push(listHref('shared')))}
          {row('Recent', 'clock', () => router.push(listHref('recent')))}
          {row('Starred', 'star', () => router.push(listHref('starred')))}
          {row('Trash', 'trash', () => router.push(listHref('trash')))}
          <View className="flex-row items-center justify-between px-4 pb-1 pt-4">
            <Text className="font-noto-medium text-[12px] text-muted-foreground">Shared drives</Text>
          </View>
          {shared.map((drive) => row(drive.name ?? 'Shared drive', 'folder', () => router.push(`/drive/${drive.id}`), drive.icon))}
          {shared.length === 0 ? (
            <View className="items-start gap-2 px-4 py-2">
              <Text className="text-[13px] text-muted-foreground">No shared drives yet.</Text>
              <Button label="New shared drive" icon="plus" variant="outline" size="sm" onPress={newDrive} />
            </View>
          ) : null}
        </ScrollView>
      )}
      <UploadBar />
      <PromptDialog request={prompt} onClose={() => setPrompt(null)} />
    </SafeAreaView>
  )
}
