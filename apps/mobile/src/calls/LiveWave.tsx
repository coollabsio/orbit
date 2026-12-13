import { useEffect, useRef } from 'react'
import { Animated, Easing, View } from 'react-native'

import { useReduceMotion } from '../ui'

/** Height and phase of each bar, as on the web. */
const BARS = [[4, 0.2], [10, 0.5], [7, 0.8]] as const
const CYCLE = 1000
const STEPS = 20
const INPUT = Array.from({ length: STEPS + 1 }, (_, step) => step / STEPS)

/** The web's `LiveWave`: the green wave of a conversation with a call. Still when the user asks for less motion. */
export function LiveWave() {
  const reduceMotion = useReduceMotion()
  const clock = useRef(new Animated.Value(0)).current

  useEffect(() => {
    if (reduceMotion) return
    const loop = Animated.loop(Animated.timing(clock, { toValue: 1, duration: CYCLE, easing: Easing.linear, useNativeDriver: true }))
    loop.start()
    return () => loop.stop()
  }, [clock, reduceMotion])

  return (
    <View className="h-2.5 flex-row items-center gap-[1.5px]" accessibilityElementsHidden importantForAccessibility="no-hide-descendants">
      {BARS.map(([height, phase]) => {
        // the web's `call-wave` keyframes: full height, 45% in the middle of the cycle
        const scaleY = clock.interpolate({ inputRange: INPUT, outputRange: INPUT.map((at) => 0.725 + 0.275 * Math.cos(2 * Math.PI * (at + phase))) })
        return <Animated.View key={phase} className="w-0.5 rounded-[1px] bg-emerald-500" style={{ height, ...(reduceMotion ? {} : { transform: [{ scaleY }] }) }} />
      })}
    </View>
  )
}
