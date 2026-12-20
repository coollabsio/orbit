import { router } from 'expo-router'
import { useState } from 'react'
import { Pressable, ScrollView, View } from 'react-native'
import { TextInput } from '../../../ui/scaled'

import { viewSections, type SavedView } from '../../../data/saved-views'
import { useSavedViews } from '../../../queries'
import { alpha, useTheme } from '../../../theme'
import { EmptyState, ErrorView, Icon, IconButton, LoadingView, PaneHeader, PullRefresh, SafeAreaView, Text } from '../../../ui'

/**
 * The web's Views page: the saved task views the user can see, favorites first, then their own, then the workspace's.
 * A row opens the view's tasks. Views are made and changed on the web.
 */
export default function ViewsScreen() {
  const { colors } = useTheme()
  const views = useSavedViews()
  const [search, setSearch] = useState('')
  const all = views.data ?? []
  const sections = viewSections(all, search)

  return (
    <SafeAreaView edges={['left', 'right']} className="flex-1 bg-background">
      <PaneHeader className="min-h-12 px-3">
        <IconButton icon="back" label="Back to tasks" color={alpha(colors.mutedForeground, 0.7)} onPress={() => (router.canGoBack() ? router.back() : router.navigate('/tasks'))} />
        <Text numberOfLines={1} className="font-noto-semibold text-[13px] flex-1 min-w-0">
          Views
        </Text>
      </PaneHeader>
      {/* its own row under the header row: as a wrapped item of the row (basis 100%), it ran past the right safe area on the iPhone Duo */}
      {all.length > 0 ? (
        <View className="mx-3 mb-3 mt-0.5 h-8.5 flex-row items-center border border-input rounded-lg bg-input/30">
          <View className="w-5.5 items-end">
            <Icon name="search" size={14} color={colors.mutedForeground} />
          </View>
          <TextInput
            accessibilityLabel="Search views"
            placeholder="Search views"
            placeholderTextColor={colors.mutedForeground}
            selectionColor={colors.primary}
            value={search}
            onChangeText={setSearch}
            returnKeyType="search"
            className="flex-1 h-8 pl-2 pr-2.5 font-noto text-[16px] text-foreground"
          />
        </View>
      ) : null}
      {!views.data ? (
        views.isError ? <ErrorView error={views.error} onRetry={() => void views.refetch()} /> : <LoadingView />
      ) : all.length === 0 ? (
        <EmptyState icon="layer" title="No views yet" description="Filter or rearrange a task page on the web, then save it as a view to come back to it." />
      ) : sections.length === 0 ? (
        <EmptyState icon="search" title="No results" description={`No views match “${search.trim()}”.`} />
      ) : (
        <ScrollView contentContainerClassName="pb-6" keyboardShouldPersistTaps="handled" refreshControl={<PullRefresh onRefresh={() => views.refetch()} />}>
          {sections.map((section) => (
            <View key={section.key}>
              <Text className="font-noto-semibold text-[12px] leading-[16px] px-3 pt-4 pb-1.5 text-muted-foreground">{section.label}</Text>
              {section.views.map((view) => (
                <ViewRow key={view.id} view={view} />
              ))}
            </View>
          ))}
        </ScrollView>
      )}
    </SafeAreaView>
  )
}

function ViewRow({ view }: { view: SavedView }) {
  const { colors } = useTheme()
  return (
    <Pressable
      accessibilityRole="link"
      accessibilityLabel={`Open ${view.name}`}
      onPress={() => router.push(`/tasks/view/${view.id}`)}
      className="min-h-11 flex-row items-center gap-2.5 border-b border-border px-3 py-1.5 active:bg-muted"
    >
      <Icon name="layer" size={15} color={view.color || alpha(colors.mutedForeground, 0.7)} />
      <View className="flex-1 min-w-0">
        <Text numberOfLines={1} className="text-[13px]">
          {view.name}
        </Text>
        {view.description ? (
          <Text numberOfLines={1} className="text-[12px] leading-[16px] text-muted-foreground">
            {view.description}
          </Text>
        ) : null}
      </View>
      {view.visibility === 'personal' ? <Icon name="lock" size={12} color={colors.mutedForeground} /> : null}
      {view.is_favorite ? <Icon name="starFilled" size={13} color={colors.mutedForeground} /> : null}
    </Pressable>
  )
}
