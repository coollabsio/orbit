import { Redirect, usePathname } from 'expo-router'
import { View } from 'react-native'
import { Tabs } from 'expo-router/js-tabs'

import { BillingBanner } from '../../components/BillingBanner'
import { Dock } from '../../components/Dock'
import { DrawerProvider } from '../../components/Drawer'
import { MailServerBanner } from '../../components/MailServerBanner'
import { TopBar } from '../../components/TopBar'
import { OpenColorScope, partScreenLayout } from '../../theme/ColorScope'
import { guestHome, guestMayOpen } from '../../data/guest'
import { useLiveUpdates } from '../../live'
import { usePushNotifications } from '../../push'
import { useIsGuest } from '../../orbit-context'
import { useStartPage } from '../../hooks/start-page'
import { useTheme } from '../../theme'

export default function TabsLayout() {
  const { colors } = useTheme()
  useLiveUpdates()
  usePushNotifications()
  const guest = useIsGuest()
  const pathname = usePathname()
  // a guest has no Home: it lands on Chat
  const choosingStart = useStartPage(!guest)
  // a guest only opens Chat and its account settings: any other tab sends it to Chat
  if (guest && !guestMayOpen(pathname)) return <Redirect href={guestHome} />
  return (
    <DrawerProvider>
      <OpenColorScope>
        <TopBar />
      </OpenColorScope>
      {/* a tab that is not open stays mounted but hidden (React Activity): a move to another tab does not render it again */}
      <Tabs activityEnabled screenLayout={partScreenLayout} tabBar={(props) => (
          <OpenColorScope>
            <MailServerBanner />
            <BillingBanner />
            <Dock {...props} />
          </OpenColorScope>
        )} screenOptions={{ headerShown: false, sceneStyle: { backgroundColor: colors.background } }}>
        <Tabs.Screen name="index" />
        <Tabs.Screen name="tasks" />
        <Tabs.Screen name="docs" />
        <Tabs.Screen name="chat" />
        <Tabs.Screen name="mail" />
        <Tabs.Screen name="settings" />
        {/* reached from the drawer, like the web's Activity: no dock item */}
        <Tabs.Screen name="activity" />
      </Tabs>
      {/* Home does not show for a moment before the app moves to the saved start page; the tabs stay mounted for the move */}
      {choosingStart && <View className="absolute inset-0 bg-background" />}
    </DrawerProvider>
  )
}
