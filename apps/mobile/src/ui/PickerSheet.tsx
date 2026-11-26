import type { ReactNode } from 'react'
import { ScrollView, View } from 'react-native'
import { useSafeAreaInsets } from 'react-native-safe-area-context'

import { useTheme } from '../theme'
import { BottomSheet } from './BottomSheet'
import { Icon } from './Icon'
import { ListRow } from './ListRow'
import { Text } from './Text'

export interface PickerOption {
  key: string
  label: string
  subtitle?: string
  leading?: ReactNode
  /** A mark before the selection check, such as a private project's lock. */
  trailing?: ReactNode
  selected?: boolean
  /** Shown dimmed and not selectable. */
  disabled?: boolean
}

/** The sheet's background: `sidebarPopover` for a sheet opened from the drawer, like the web sidebar's menus. */
export type PickerSurface = 'popover' | 'sidebarPopover'

const SURFACE: Record<PickerSurface, string> = { popover: 'bg-popover', sidebarPopover: 'bg-sidebar-popover' }

/** A bottom sheet with one choice per row. Tapping outside closes it. */
export function PickerSheet({
  visible,
  title,
  options,
  onSelect,
  onClose,
  surface = 'popover',
}: {
  visible: boolean
  title: string
  options: readonly PickerOption[]
  onSelect: (key: string) => void
  onClose: () => void
  surface?: PickerSurface
}) {
  const { colors } = useTheme()
  const insets = useSafeAreaInsets()
  return (
    <BottomSheet visible={visible} onClose={onClose} maxHeight={0.7} className={`rounded-t-xl border border-border ${SURFACE[surface]}`} style={{ paddingBottom: insets.bottom + 8 }}>
        <Text className="p-4 pb-2 font-noto-semibold text-[17px] leading-[22px]">{title}</Text>
        <ScrollView>
          {options.map((option) => (
            <View key={option.key} className={option.disabled ? 'opacity-50' : ''}>
              <ListRow
                title={option.label}
                subtitle={option.subtitle}
                leading={option.leading}
                trailing={option.trailing || option.selected ? (
                  <View className="flex-row items-center gap-2">
                    {option.trailing}
                    {option.selected ? <Icon name="check" size={18} color={colors.primary} /> : null}
                  </View>
                ) : undefined}
                onPress={option.disabled ? undefined : () => onSelect(option.key)}
              />
            </View>
          ))}
        </ScrollView>
    </BottomSheet>
  )
}
