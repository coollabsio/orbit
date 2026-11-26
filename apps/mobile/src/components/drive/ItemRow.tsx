import { Pressable, View } from 'react-native'

import type { DriveItem } from '@orbit/api/generated/types.gen'

import { itemSubtitle } from '../../drive/browse'
import { type ViewerKind, viewerKind } from '../../drive/driveLib'
import { alpha, useTheme } from '../../theme'
import { Icon, type IconName, IconButton, Spinner, Text } from '../../ui'

const FILE_ICONS: Record<ViewerKind, IconName> = {
  image: 'gallery',
  video: 'videoPlay',
  audio: 'headphone',
  pdf: 'docs',
  text: 'documentCode',
  markdown: 'documentCode',
  none: 'document',
}

export const itemIcon = (item: Pick<DriveItem, 'kind' | 'media_type' | 'name'>): IconName => (item.kind === 'folder' ? 'folder' : FILE_ICONS[viewerKind(item.media_type, item.name)])

/**
 * One file or folder of a list. A tap opens it, a long press (or the `…` button) opens its menu. An upload that is still
 * processing shows a spinner and cannot be opened; a failed one shows its error, and its menu has Remove.
 */
export function ItemRow({
  item,
  subtitle,
  starred,
  openable,
  onOpen,
  onMenu,
}: {
  item: DriveItem
  /** Replaces the default (date and size), for example the folder a search hit is in. */
  subtitle?: string
  starred?: boolean
  /** False in the trash: a trashed item has no screen. */
  openable: boolean
  onOpen: (item: DriveItem) => void
  onMenu: (item: DriveItem) => void
}) {
  const { colors } = useTheme()
  const ready = item.status === 'ready'
  const failed = item.status === 'failed'
  const processing = !ready && !failed
  const muted = alpha(colors.mutedForeground, 0.7)
  return (
    <Pressable
      accessibilityRole="button"
      accessibilityLabel={`${item.kind === 'folder' ? 'Folder' : 'File'} ${item.name}`}
      accessibilityHint={ready && openable ? 'Opens it. Long press for more actions.' : undefined}
      accessibilityState={{ disabled: !ready || !openable }}
      // not `disabled`: that would also drop the long press, and a trashed or failed row has a menu
      onPress={() => {
        if (ready && openable) onOpen(item)
      }}
      onLongPress={() => onMenu(item)}
      className="min-h-[52px] flex-row items-center gap-3 pl-4 pr-2 active:bg-accent"
    >
      <View className="size-8 items-center justify-center rounded-lg bg-muted">
        {processing ? <Spinner /> : <Icon name={failed ? 'warning' : itemIcon(item)} size={18} color={failed ? colors.destructive : item.kind === 'folder' ? colors.primary : colors.mutedForeground} />}
      </View>
      <View className="min-w-0 flex-1 gap-0.5 py-2">
        <Text numberOfLines={1} className="font-noto-medium text-[14px] leading-[19px]">
          {item.name}
        </Text>
        <Text numberOfLines={1} className={`text-[12px] leading-[16px] ${failed ? 'text-destructive' : 'text-muted-foreground'}`}>
          {failed ? 'Upload failed' : (subtitle ?? itemSubtitle(item))}
        </Text>
      </View>
      {starred ? <Icon name="starFilled" size={14} color={colors.primary} /> : null}
      {processing ? null : <IconButton icon="more" label={`Actions for ${item.name}`} color={muted} onPress={() => onMenu(item)} />}
    </Pressable>
  )
}
