import { Pressable, ScrollView, View } from 'react-native'
import { useSafeAreaInsets } from 'react-native-safe-area-context'

import { DEFAULT_HOME_LAYOUT, HOME_SECTION_LABELS, type HomeLayout, type HomeSection, type HomeSectionId, isHomeSectionId, moveSection, START_PAGE_LABELS, START_PAGES, type StartPage } from '../../data/home-layout'
import { useTheme } from '../../theme'
import { BottomSheet, Button, Icon, IconButton, LabelTip, Text } from '../../ui'
import { OptionText, Toggle } from '../settings/Shell'

/** The web's Customize Home dialog: sets the page the app opens on (for the user, or for this device only), shows,
 *  hides and orders the Home sections. Each change saves at once. The phone always shows one column, so the web's
 *  Columns choice is not here. The start pages are a list, not a picker, because a sheet cannot open another sheet. */
export function CustomizeHomeSheet({ visible, onClose, layout, loaded, failed, onRetry, sections, onChange, start, deviceStart, onDeviceStartChange }: {
  visible: boolean
  onClose: () => void
  layout: HomeLayout
  /** The user's layout came from the server. Until then only this device's start page can change. */
  loaded: boolean
  /** The layout did not load. */
  failed: boolean
  onRetry: () => void
  /** Every section in display order (resolveSections). */
  sections: HomeSection[]
  onChange: (layout: HomeLayout) => void
  /** The page the app opens on here (startPageOf). */
  start: StartPage
  /** This device's own start page; `null` follows the user's; `undefined` while the device storage is read. */
  deviceStart: string | null | undefined
  onDeviceStartChange: (page: string | null) => void
}) {
  const insets = useSafeAreaInsets()
  const { colors } = useTheme()
  // until the device's choice is read, a start-page change could go to the wrong place (shared vs this device)
  const startKnown = deviceStart !== undefined
  const deviceOnly = startKnown && deviceStart !== null
  // the user's start page cannot change before the user's layout loads
  const startLocked = !startKnown || (!deviceOnly && !loaded)
  const setStart = (page: StartPage) => (deviceOnly ? onDeviceStartChange(page) : onChange({ ...layout, start_page: page }))
  const rows = sections.filter((section): section is HomeSection & { id: HomeSectionId } => isHomeSectionId(section.id))
  const setSections = (next: HomeSection[]) => onChange({ ...layout, sections: next })
  return (
    <BottomSheet visible={visible} onClose={onClose} className="bg-popover rounded-t-[12px] border-t border-border p-4 gap-4" style={{ paddingBottom: Math.max(16, insets.bottom) }}>
      <Text className="font-noto-semibold text-[16px]">Customize Home</Text>
      {loaded ? null : (
        <View className="flex-row items-center justify-between gap-3">
          <Text className="text-[14px] text-muted-foreground flex-1">{failed ? 'Could not load your Home settings.' : 'Loading your Home settings…'}</Text>
          {failed ? <Button label="Retry" variant="outline" size="sm" onPress={onRetry} /> : null}
        </View>
      )}
      <ScrollView bounces={false} contentContainerClassName="gap-4">
        <View className="gap-2">
          <LabelTip label="Open Orbit on" text="The page the app shows when you open it. A link or a notification still opens its own page." />
          <View accessibilityRole="radiogroup" accessibilityLabel="Open Orbit on" className={`rounded-lg shadow-[0_0_0_1px_var(--color-border)] ${startLocked ? 'opacity-50' : ''}`}>
            {START_PAGES.map((page, index) => (
              <Pressable
                key={page}
                accessibilityRole="radio"
                accessibilityState={{ selected: page === start, disabled: startLocked }}
                disabled={startLocked}
                onPress={() => setStart(page)}
                className={`min-h-11 flex-row items-center px-3 border-border active:bg-muted ${index === START_PAGES.length - 1 ? 'border-b-0' : 'border-b'}`}
              >
                <Text className="text-[14px] flex-1">{START_PAGE_LABELS[page]}</Text>
                {page === start ? <Icon name="check" size={16} color={colors.foreground} /> : null}
              </Pressable>
            ))}
          </View>
          <View className="flex-row items-center gap-3 pt-1">
            <OptionText title="Only on this device" help="Off: the app and every browser open on the same page. On: this device keeps its own choice." />
            <Toggle
              label="Only on this device"
              value={deviceOnly}
              // turning it off saves the user's start page
              disabled={!startKnown || (deviceOnly && !loaded)}
              onChange={(on) => {
                if (on) onDeviceStartChange(start)
                else {
                  // the device's page becomes the user's page on every device
                  onDeviceStartChange(null)
                  onChange({ ...layout, start_page: start })
                }
              }}
            />
          </View>
        </View>
        <View accessibilityLabel="Sections" className="rounded-lg shadow-[0_0_0_1px_var(--color-border)]">
          {rows.map((section, index) => {
            const label = HOME_SECTION_LABELS[section.id]
            return (
              <View key={section.id} className={`min-h-11 flex-row items-center gap-2.5 px-3 py-1 border-border ${index === rows.length - 1 ? 'border-b-0' : 'border-b'}`}>
                <Toggle
                  label={`Show ${label}`}
                  value={!section.hidden}
                  disabled={!loaded}
                  onChange={(shown) => setSections(sections.map((item) => (item.id === section.id ? { ...item, hidden: !shown } : item)))}
                />
                <Text numberOfLines={1} className="text-[14px] flex-1">
                  {label}
                </Text>
                <IconButton icon="arrowUp" label={`Move ${label} up`} size={32} disabled={!loaded || index === 0} onPress={() => setSections(moveSection(sections, section.id, -1, isHomeSectionId))} />
                <IconButton icon="arrowDown" label={`Move ${label} down`} size={32} disabled={!loaded || index === rows.length - 1} onPress={() => setSections(moveSection(sections, section.id, 1, isHomeSectionId))} />
              </View>
            )
          })}
        </View>
      </ScrollView>
      <View className="flex-row justify-end gap-2">
        <Button label="Reset to default" variant="ghost" disabled={!loaded} onPress={() => { onDeviceStartChange(null); onChange(DEFAULT_HOME_LAYOUT) }} />
        <Button label="Done" variant="outline" onPress={onClose} />
      </View>
    </BottomSheet>
  )
}
