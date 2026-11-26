import { Redirect, router, useLocalSearchParams } from 'expo-router'

import { DriveBrowser } from '../../../../components/drive/DriveBrowser'
import { useItem } from '../../../../hooks/drive'
import { alpha, useTheme } from '../../../../theme'
import { EmptyState, ErrorView, IconButton, LoadingView, PaneHeader, SafeAreaView } from '../../../../ui'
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
  if (item.isError) {
    const gone = item.error instanceof ApiProblem && item.error.status === 404
    return (
      <SafeAreaView edges={['left', 'right']} className="flex-1 bg-background">
        {header}
        {gone ? <EmptyState icon="folder" title="Folder not found" description="It was deleted, or you cannot open it." /> : <ErrorView error={item.error} onRetry={() => void item.refetch()} />}
      </SafeAreaView>
    )
  }
  // a file link that went through the folder route
  if (item.data.item.kind !== 'folder') return <Redirect href={`/drive/file/${id}`} />
  return <DriveBrowser key={id} source={{ kind: 'folder', driveId: item.data.item.drive_id, folderId: id }} />
}
