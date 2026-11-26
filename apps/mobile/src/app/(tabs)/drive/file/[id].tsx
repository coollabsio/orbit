import { router, useLocalSearchParams } from 'expo-router'

import { useItem } from '../../../../hooks/drive'
import { alpha, useTheme } from '../../../../theme'
import { EmptyState, ErrorView, HeaderTitle, IconButton, LoadingView, PaneHeader, SafeAreaView } from '../../../../ui'

/**
 * A file. A placeholder: the viewer (image, video, audio, PDF, text, details) replaces the body in the file viewer work;
 * the route, its param and the header stay.
 */
export default function FileScreen() {
  const { id } = useLocalSearchParams<{ id: string }>()
  const { colors } = useTheme()
  const item = useItem(id)
  return (
    <SafeAreaView edges={['left', 'right']} className="flex-1 bg-background">
      <PaneHeader className="min-h-12 px-3">
        <IconButton icon="back" label="Back" color={alpha(colors.mutedForeground, 0.7)} onPress={() => (router.canGoBack() ? router.back() : router.navigate('/drive'))} />
        <HeaderTitle>{item.data?.item.name ?? 'File'}</HeaderTitle>
      </PaneHeader>
      {item.isPending ? <LoadingView /> : item.isError ? <ErrorView error={item.error} onRetry={() => void item.refetch()} /> : <EmptyState icon="document" title={item.data.item.name} description="The viewer for this file is not available yet." />}
    </SafeAreaView>
  )
}
