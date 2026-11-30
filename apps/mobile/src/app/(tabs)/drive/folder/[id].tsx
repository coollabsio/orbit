import { router, useLocalSearchParams } from 'expo-router'

import { DriveBrowser } from '../../../../components/drive/DriveBrowser'
import { itemHref, loadFailed } from '../../../../drive/browse'
import { useItem } from '../../../../hooks/drive'
import { alpha, useTheme } from '../../../../theme'
import { Button, EmptyState, ErrorView, IconButton, LoadingView, PaneHeader, SafeAreaView } from '../../../../ui'
import { ApiProblem } from '@orbit/api/problem'

/** A folder: the screen needs its drive, which only the item knows (a notification links to the folder alone). */
export default function FolderScreen() {
  const { id } = useLocalSearchParams<{ id: string }>()
  const { colors } = useTheme()
  const item = useItem(id)
  const header = (
    <PaneHeader className="min-h-12 px-3">
      <IconButton icon="back" label="Back" color={alpha(colors.mutedForeground, 0.7)} onPress={() => (router.canGoBack() ? router.back() : router.navigate('/drive'))} />
    </PaneHeader>
  )
  if (item.isPending) {
    return (
      <SafeAreaView edges={['left', 'right']} className="flex-1 bg-background">
        {header}
        <LoadingView />
      </SafeAreaView>
    )
  }
  if (loadFailed(item) || !item.data) {
    const gone = item.error instanceof ApiProblem && item.error.status === 404
    return (
      <SafeAreaView edges={['left', 'right']} className="flex-1 bg-background">
        {header}
        {gone ? <EmptyState icon="folder" title="Folder not found" description="It was deleted, or you cannot open it." /> : <ErrorView error={item.error} onRetry={() => void item.refetch()} />}
      </SafeAreaView>
    )
  }
  const open = item.data.item
  // A file link that went through the folder route. The viewer is a modal over the tabs: a redirect would replace them.
  if (open.kind !== 'folder') {
    return (
      <SafeAreaView edges={['left', 'right']} className="flex-1 bg-background">
        {header}
        <EmptyState icon="document" title="This is a file" action={<Button label="Open file" variant="outline" onPress={() => router.push(itemHref(open) as never)} />} />
      </SafeAreaView>
    )
  }
  return <DriveBrowser key={id} source={{ kind: 'folder', driveId: open.drive_id, folderId: id }} />
}
