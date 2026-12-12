import { useLocalSearchParams } from 'expo-router'

import { DriveBrowser } from '../../../components/drive/DriveBrowser'

/** The root of one drive (a notification of a shared drive opens it). */
export default function DriveRootScreen() {
  const { driveId } = useLocalSearchParams<{ driveId: string }>()
  return <DriveBrowser key={driveId} source={{ kind: 'folder', driveId }} />
}
