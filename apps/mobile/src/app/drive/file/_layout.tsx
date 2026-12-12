import { Stack } from 'expo-router'

import { useTheme } from '../../../theme'

/** The Drive file viewer: a full-screen modal over the current tab (the root layout presents it); Share pushes inside it. */
export default function DriveFileLayout() {
  const { colors } = useTheme()
  return <Stack screenOptions={{ headerShown: false, contentStyle: { backgroundColor: colors.background } }} />
}
