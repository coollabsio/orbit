import { useLocalSearchParams } from 'expo-router'

import { FileViewer } from '../../../../components/drive/FileViewer'

/** A Drive file: the viewer for its kind, over the tab it was opened from (the web's `?file=<id>` overlay). */
export default function FileScreen() {
  const { id } = useLocalSearchParams<{ id: string }>()
  return <FileViewer itemId={id} />
}
