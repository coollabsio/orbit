import { useLocalSearchParams } from 'expo-router'

import { FileViewer } from '../../../../components/drive/FileViewer'

/** A Drive file: the viewer for its kind (the web's `/drive/file/:id`). */
export default function FileScreen() {
  const { id } = useLocalSearchParams<{ id: string }>()
  return <FileViewer itemId={id} />
}
