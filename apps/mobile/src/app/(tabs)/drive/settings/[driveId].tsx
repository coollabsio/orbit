import { useLocalSearchParams } from 'expo-router'

import { SharedDriveSettings } from '../../../../components/drive/SharedDriveSettings'

/** The settings of a shared drive: name, linked project, members and deletion. */
export default function DriveSettingsScreen() {
  const { driveId } = useLocalSearchParams<{ driveId: string }>()
  return <SharedDriveSettings driveId={driveId} />
}
