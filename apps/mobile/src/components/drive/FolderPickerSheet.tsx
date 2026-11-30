import { useState } from 'react'
import { View } from 'react-native'

import type { DriveCrumb } from '@orbit/api/generated/types.gen'

import { useChildren } from '../../hooks/drive'
import { alpha, useTheme } from '../../theme'
import { Button, Icon, IconButton, ListRow, Spinner, Text } from '../../ui'
import { Select } from '../settings/Shell'
import { Sheet, SheetList, SheetNote } from '../tasks/Sheet'

/**
 * The web's `FolderPicker` as a sheet: walk the folders of one drive and choose where to put the items. `exclude` holds
 * the folders being moved, which can be neither chosen nor entered. `onPick(null)` is the drive root. With `drives` and
 * `onDriveChange` a drive switcher shows above the folders (Save to Drive picks among the drives the user can edit).
 */
export function FolderPickerSheet({
  visible,
  title,
  confirmLabel,
  driveId,
  driveName,
  exclude,
  opened,
  drives,
  onDriveChange,
  onPick,
  onClose,
}: {
  visible: boolean
  title: string
  confirmLabel: string
  driveId: string
  driveName: string
  exclude: ReadonlySet<string>
  /** Changes with each opening, so the walk starts at the root again. */
  opened: number
  drives?: readonly { id: string; name: string }[]
  onDriveChange?: (driveId: string) => void
  onPick: (parentId: string | null) => void
  onClose: () => void
}) {
  return (
    <Sheet visible={visible} title={title} onClose={onClose}>
      {drives && drives.length > 1 && onDriveChange ? (
        <View className="mx-4 mb-2">
          <Select label="Drive" value={driveId} options={drives.map((drive) => ({ value: drive.id, label: drive.name }))} onChange={onDriveChange} />
        </View>
      ) : null}
      <Folders key={`${opened}/${driveId}`} confirmLabel={confirmLabel} driveId={driveId} driveName={driveName} exclude={exclude} onPick={onPick} />
    </Sheet>
  )
}

function Folders({ confirmLabel, driveId, driveName, exclude, onPick }: { confirmLabel: string; driveId: string; driveName: string; exclude: ReadonlySet<string>; onPick: (parentId: string | null) => void }) {
  const { colors } = useTheme()
  const [trail, setTrail] = useState<DriveCrumb[]>([])
  const current = trail.at(-1)?.id ?? null
  const children = useChildren(driveId, current)
  const folders = (children.data?.pages.flatMap((page) => page.items) ?? []).filter((item) => item.kind === 'folder' && item.status === 'ready' && !exclude.has(item.id))
  const muted = alpha(colors.mutedForeground, 0.7)
  return (
    <>
      <View className="mx-4 mb-2 flex-row items-center gap-1">
        {trail.length > 0 ? <IconButton icon="back" label="Up one folder" onPress={() => setTrail(trail.slice(0, -1))} /> : null}
        <Text numberOfLines={1} className="min-w-0 flex-1 font-noto-medium text-[13px] text-muted-foreground">
          {[driveName, ...trail.map((crumb) => crumb.name)].join(' / ')}
        </Text>
      </View>
      <SheetList>
        {children.isPending ? (
          <View className="items-center py-6">
            <Spinner />
          </View>
        ) : null}
        {children.isError ? <SheetNote>Could not load the folders.</SheetNote> : null}
        {children.isSuccess && folders.length === 0 ? <SheetNote>No folders here</SheetNote> : null}
        {folders.map((folder) => (
          <ListRow
            key={folder.id}
            title={folder.name}
            leading={<Icon name="folder" size={18} color={colors.primary} />}
            trailing={<Icon name="chevronRight" size={14} color={muted} />}
            onPress={() => setTrail([...trail, { id: folder.id, name: folder.name }])}
          />
        ))}
        {children.hasNextPage ? (
          <View className="items-center py-2">
            <Button label="Load more" variant="ghost" size="sm" loading={children.isFetchingNextPage} onPress={() => void children.fetchNextPage()} />
          </View>
        ) : null}
      </SheetList>
      <View className="px-4 pt-2">
        <Button label={confirmLabel} block onPress={() => onPick(current)} />
      </View>
    </>
  )
}
