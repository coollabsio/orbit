import { useEffect, useRef } from 'react'
import { Animated, Easing } from 'react-native'

import { typingLabel, typingNames, useTyping } from '../../data/chat-typing'
import { useOrbit } from '../../orbit-context'
import { usePeople } from '../../queries'
import { Text } from '../../ui'

/**
 * "Ada is typing…" (or "Orbit is typing…" while it answers a mention) above the composer, as on the web. The line keeps
 * its height when nobody types, so the composer does not move; the words fade in and out.
 */
export function TypingLine({ conversationId, threadRootId = null }: { conversationId: string; threadRootId?: string | null }) {
  const { user } = useOrbit()
  const people = usePeople()
  const ids = useTyping(conversationId, threadRootId)
  const label = typingLabel(typingNames(ids, user.id, (id) => people.find((person) => person.id === id)?.name))
  // the last words stay while they fade out
  const shown = useRef(label)
  if (label) shown.current = label
  const opacity = useRef(new Animated.Value(label ? 1 : 0)).current
  useEffect(() => {
    const fade = Animated.timing(opacity, { toValue: label ? 1 : 0, duration: 150, easing: Easing.out(Easing.quad), useNativeDriver: true })
    fade.start()
    return () => fade.stop()
  }, [label, opacity])

  return (
    <Animated.View style={{ opacity }} className="h-5 justify-center px-4" accessibilityLiveRegion="polite" accessibilityElementsHidden={!label} importantForAccessibility={label ? 'auto' : 'no-hide-descendants'}>
      <Text className="text-[12px] leading-[16px] text-muted-foreground" numberOfLines={1}>
        {shown.current ? `${shown.current}…` : ''}
      </Text>
    </Animated.View>
  )
}
