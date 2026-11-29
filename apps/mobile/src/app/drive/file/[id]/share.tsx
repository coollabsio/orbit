import { useLocalSearchParams } from 'expo-router'

import { ShareSheet } from '../../../../components/drive/ShareSheet'

/** Share the open file: pushed inside the viewer's modal, so going back shows the file again. */
export default function FileShareScreen() {
  const { id } = useLocalSearchParams<{ id: string }>()
  return <ShareSheet itemId={id} modal />
}
