import { router } from 'expo-router'
import { useState } from 'react'
import { Alert } from 'react-native'

import type { DriveSaveSource } from '@orbit/api/generated/types.gen'

import { driveDisplayName, saveBody, saveErrorMessage, saveTargets } from '../../drive/shareLib'
import { itemHref } from '../../drive/browse'
import { useDrives, useSaveToDrive } from '../../hooks/drive'
import { useIsGuest } from '../../orbit-context'
import { FolderPickerSheet } from './FolderPickerSheet'

const NONE: ReadonlySet<string> = new Set()

/**
 * "Save to Drive" for a file Orbit holds (the web's `SaveToDriveAction`): `start(source)` opens a folder picker over the
 * drives the user can edit (My Drive root first), saves the file there and tells the user, with Open. Render `element`
 * once next to the menu that calls `start`. `available` is false for a guest, who has no Drive: leave the menu entry out.
 */
export function useSaveToDriveFlow() {
  const guest = useIsGuest()
  const drives = useDrives(!guest)
  const save = useSaveToDrive()
  const [source, setSource] = useState<DriveSaveSource | null>(null)
  const [driveId, setDriveId] = useState<string | null>(null)
  const [opened, setOpened] = useState(0)

  const targets = saveTargets(drives.data ?? [])
  const current = targets.find((drive) => drive.id === driveId) ?? targets[0]

  const start = (next: DriveSaveSource) => {
    if (!current) {
      Alert.alert(drives.isError ? 'Your drives could not be loaded' : 'Loading your drives…')
      return
    }
    setDriveId(null)
    setSource(next)
    setOpened((count) => count + 1)
  }

  const pick = async (parentId: string | null) => {
    const file = source
    setSource(null)
    if (!current || !file) return
    try {
      const item = await save.mutateAsync(saveBody(current.id, parentId, file))
      Alert.alert('Saved to Drive', item.name, [{ text: 'Open', onPress: () => router.push(itemHref(item) as never) }, { text: 'Done', style: 'cancel' }])
    } catch (error) {
      Alert.alert(saveErrorMessage(error))
    }
  }

  const element = current ? (
    <FolderPickerSheet
      visible={source !== null}
      title="Save to Drive"
      confirmLabel="Save here"
      driveId={current.id}
      driveName={driveDisplayName(current)}
      exclude={NONE}
      opened={opened}
      drives={targets.map((drive) => ({ id: drive.id, name: driveDisplayName(drive) }))}
      onDriveChange={setDriveId}
      onPick={(parentId) => void pick(parentId)}
      onClose={() => setSource(null)}
    />
  ) : null

  return { available: !guest, start, element, saving: save.isPending }
}
