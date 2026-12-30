import { type ReactNode, useState } from 'react'
import { ScrollView, View } from 'react-native'
import { TextInput } from '../../ui/scaled'
import { useSafeAreaInsets } from 'react-native-safe-area-context'
import { useAfterDismiss } from '../../ui/Modal'

import { useTheme } from '../../theme'
import { BottomSheet, Icon, type IconName, ListRow, Text } from '../../ui'

/**
 * Which sheet a screen shows. A screen has one sheet whose content changes (a menu row that opens a picker swaps the
 * content in place), so iOS never has to present a modal while another one is closing. The content stays while the
 * sheet slides out.
 */
export function useSheet<S>() {
  const [sheet, setSheet] = useState<S | null>(null)
  const [visible, setVisible] = useState(false)
  const after = useAfterDismiss()
  return {
    sheet,
    visible,
    open: (next: S) => {
      setSheet(next)
      setVisible(true)
    },
    close: () => setVisible(false),
    /** Closes, then runs `run` once the sheet is gone: for a share sheet or another modal. Give `onDismiss` to `Sheet`. */
    closeThen: (run: () => void) => {
      after.later(run)
      setVisible(false)
    },
    onDismiss: after.onDismiss,
  }
}

/** The bottom sheet of every task picker (the `PickerSheet` look): a title over the content. Tapping outside closes it. */
export function Sheet({ visible, title, onClose, onDismiss, children }: { visible: boolean; title: string; onClose: () => void; onDismiss?: () => void; children: ReactNode }) {
  const insets = useSafeAreaInsets()
  return (
    <BottomSheet visible={visible} onClose={onClose} onDismiss={onDismiss} avoidKeyboard className="rounded-t-xl border border-border bg-popover" style={{ paddingBottom: insets.bottom + 8 }}>
          <Text numberOfLines={1} className="shrink-0 p-4 pb-2 font-noto-semibold text-[17px] leading-[22px]">
            {title}
          </Text>
          {children}
    </BottomSheet>
  )
}

/** The rows of a sheet, scrolling under its title and search. */
export function SheetList({ children }: { children: ReactNode }) {
  return (
    <ScrollView keyboardShouldPersistTaps="handled" className="shrink">
      {children}
    </ScrollView>
  )
}

export function SheetSearch({ value, onChange, placeholder, autoFocus = false }: { value: string; onChange: (text: string) => void; placeholder: string; autoFocus?: boolean }) {
  const { colors, scheme } = useTheme()
  return (
    <View className="mx-4 mb-2 flex-row items-center gap-2 h-9 px-2.5 rounded-lg border border-input">
      <Icon name="search" size={16} color={colors.mutedForeground} />
      <TextInput
        value={value}
        onChangeText={onChange}
        placeholder={placeholder}
        accessibilityLabel={placeholder}
        placeholderTextColor={colors.mutedForeground}
        selectionColor={colors.primary}
        keyboardAppearance={scheme}
        autoFocus={autoFocus}
        autoCorrect={false}
        autoCapitalize="none"
        className="flex-1 font-noto text-[16px] leading-[22px] p-0 text-foreground"
      />
    </View>
  )
}

/** One sheet row. `checked` draws the check of a chosen row (single or multi choice); `badge` sits before it. */
export function SheetRow({ label, subtitle, leading, icon, badge, checked, onPress }: { label: string; subtitle?: string; leading?: ReactNode; icon?: IconName; badge?: ReactNode; checked?: boolean; onPress: () => void }) {
  const { colors } = useTheme()
  return (
    <ListRow
      title={label}
      subtitle={subtitle}
      leading={leading ?? (icon ? <Icon name={icon} size={18} color={colors.mutedForeground} /> : undefined)}
      trailing={
        badge || checked ? (
          <>
            {badge}
            {checked ? <Icon name="check" size={18} color={colors.primary} /> : null}
          </>
        ) : undefined
      }
      onPress={onPress}
    />
  )
}

/** Quiet text in a sheet: an empty list, a loading search, an error. */
export function SheetNote({ children, tone = 'muted' }: { children: ReactNode; tone?: 'muted' | 'destructive' }) {
  return <Text className={`text-[13px] px-4 py-3 ${tone === 'destructive' ? 'text-destructive' : 'text-muted-foreground'}`}>{children}</Text>
}
