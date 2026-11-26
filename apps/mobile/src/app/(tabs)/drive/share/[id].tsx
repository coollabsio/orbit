import { useLocalSearchParams } from 'expo-router'

import { ShareSheet } from '../../../../components/drive/ShareSheet'

/** Share a Drive item (the web's share dialog). */
export default function ShareScreen() {
  const { id } = useLocalSearchParams<{ id: string }>()
  return <ShareSheet itemId={id} />
}
