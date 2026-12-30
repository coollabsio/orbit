import { View } from 'react-native'

import { Text } from '../ui'

/** The web `AgentBadge`: marks an agent, a member for an AI agent or bot that acts through API tokens. */
export function AgentBadge() {
  return (
    <View className="h-4 justify-center rounded-full bg-secondary px-1.5">
      <Text className="font-noto-medium text-[10px] leading-[14px] text-secondary-foreground">Agent</Text>
    </View>
  )
}
