import { elapsedText, runStarted, toolInfo, type MessageLayout, type WorkStep } from '@orbit/assistant'
import type { UIMessage } from 'ai'
import { useEffect, useRef, useState } from 'react'
import { Animated, Easing, Pressable, ScrollView, View } from 'react-native'

import { useTheme } from '../../theme'
import { Icon, Text, useReduceMotion } from '../../ui'
import { Markdown } from './Markdown'
import { renderers } from './renderers'

// When the screen first saw each running message whose run does not say when it started.
const seen = new Map<string, number>()

/** Time since the run started, while it runs; null after. */
function useElapsed(id: string, running: boolean, since: number | null): string | null {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    if (!running) {
      seen.delete(id)
      return
    }
    if (!seen.has(id)) seen.set(id, Date.now())
    const timer = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(timer)
  }, [id, running])
  if (!running) return null
  return elapsedText(now - (since ?? seen.get(id) ?? now))
}

/** The work's dot: it breathes while the run works (still when motion is reduced). */
export function WorkDot({ running }: { running: boolean }) {
  const reduce = useReduceMotion()
  const opacity = useRef(new Animated.Value(1)).current
  useEffect(() => {
    if (!running || reduce) {
      opacity.setValue(1)
      return
    }
    const loop = Animated.loop(
      Animated.sequence([
        Animated.timing(opacity, { toValue: 0.35, duration: 600, useNativeDriver: true }),
        Animated.timing(opacity, { toValue: 1, duration: 600, useNativeDriver: true }),
      ]),
    )
    loop.start()
    return () => loop.stop()
  }, [running, reduce, opacity])
  return <Animated.View className={`size-1.5 rounded-full ${running ? 'bg-primary' : 'bg-muted-foreground'}`} style={{ opacity }} />
}

// the sweep of the web's shimmer: a soft band, made of slices of the label in the foreground colour
const BAND = [0.25, 0.55, 0.9, 0.55, 0.25]
const SLICE = 8

/**
 * The label of a step that is working: muted text with a lighter band sweeping across, every 1.8 s, as on the web.
 * Copies of the label, each clipped to one slice of the band, move with it, so the text stays in place.
 */
function Shimmer({ text, className }: { text: string; className: string }) {
  const { colors } = useTheme()
  const reduce = useReduceMotion()
  const [width, setWidth] = useState(0)
  const x = useRef(new Animated.Value(-BAND.length * SLICE)).current
  useEffect(() => {
    if (reduce || !width) return
    x.setValue(-BAND.length * SLICE)
    const loop = Animated.loop(Animated.timing(x, { toValue: width, duration: 1800, easing: Easing.linear, useNativeDriver: true }))
    loop.start()
    return () => loop.stop()
  }, [reduce, width, x])
  return (
    <View className="min-w-0 shrink" onLayout={(event) => setWidth(event.nativeEvent.layout.width)}>
      <Text numberOfLines={1} className={`${className} text-muted-foreground`}>
        {text}
      </Text>
      {reduce || !width
        ? null
        : BAND.map((opacity, i) => {
            const left = Animated.add(x, i * SLICE)
            return (
              <Animated.View key={i} pointerEvents="none" className="absolute top-0 bottom-0 overflow-hidden" style={{ width: SLICE, transform: [{ translateX: left }] }}>
                <Animated.View style={{ width, transform: [{ translateX: Animated.multiply(left, -1) }] }}>
                  <Text numberOfLines={1} className={className} style={{ color: colors.foreground, opacity }}>
                    {text}
                  </Text>
                </Animated.View>
              </Animated.View>
            )
          })}
    </View>
  )
}

function StepIcon({ step }: { step: WorkStep }) {
  const { colors } = useTheme()
  if (step.outcome === 'working') return <WorkDot running />
  if (step.outcome === 'failed') return <Icon name="danger" size={14} color={colors.destructive} />
  if (step.outcome === 'denied') return <Icon name="closeCircle" size={14} color={colors.mutedForeground} />
  return <Icon name={step.kind === 'read' ? 'search' : step.kind === 'write' ? 'edit2' : 'magicStar'} size={14} color={colors.mutedForeground} />
}

/** What a step opens to: the card of a read, or the call as the model sent it and what came back. */
function StepDetail({ step, part }: { step: WorkStep; part: UIMessage['parts'][number] }) {
  const info = toolInfo(part)
  const call = part as { input?: unknown; output?: unknown; errorText?: string }
  const Rendered = info?.renders ? renderers[info.renders] : undefined
  if (Rendered && step.outcome === 'done' && step.kind === 'read') return <Rendered name={step.name} input={call.input} output={call.output} />
  return (
    <ScrollView nestedScrollEnabled className="max-h-60 rounded-md bg-muted/60 p-2">
      <Text selectable className="font-mono text-[11px] leading-[16px]">
        {JSON.stringify({ input: call.input, ...(call.output !== undefined ? { output: call.output } : {}), ...(call.errorText ? { error: call.errorText } : {}) }, null, 2)}
      </Text>
    </ScrollView>
  )
}

function StepRow({ step, part }: { step: WorkStep; part: UIMessage['parts'][number] }) {
  const [open, setOpen] = useState(false)
  const done = step.outcome !== 'working'
  return (
    <View className="min-w-0">
      <Pressable
        accessibilityRole="button"
        accessibilityLabel={[step.label, step.detail].filter(Boolean).join(', ')}
        accessibilityState={{ expanded: done ? open : undefined, disabled: !done }}
        disabled={!done}
        onPress={() => setOpen((o) => !o)}
        className="min-h-8 flex-row items-center gap-2 active:opacity-60"
      >
        <View className="size-4 items-center justify-center bg-background">
          <StepIcon step={step} />
        </View>
        {step.outcome === 'working' ? (
          <Shimmer text={step.label} className="text-[13px]" />
        ) : (
          <Text numberOfLines={1} className={`shrink-0 text-[13px] ${step.outcome === 'failed' ? 'text-destructive' : 'text-muted-foreground'}`}>
            {step.label}
          </Text>
        )}
        {step.detail ? (
          <Text numberOfLines={1} className="shrink text-[13px] text-muted-foreground/70">
            {step.detail}
          </Text>
        ) : null}
      </Pressable>
      {open ? (
        <View className="mb-1.5 ml-6 mt-1 min-w-0">
          <StepDetail step={step} part={part} />
        </View>
      ) : null}
    </View>
  )
}

/**
 * The work of a run, above its answer, as the web's `WorkLog`: one line that says what the run does now (with its
 * clock) or what it did, and a press lists every step in order, with the notes the model wrote between them.
 */
export function WorkLog({ message, layout }: { message: UIMessage; layout: MessageLayout }) {
  const { colors } = useTheme()
  const [open, setOpen] = useState(false)
  // a stalled run moves no more: no clock, no breathing dot
  const running = layout.status === 'running' && !layout.stalled
  const waiting = layout.status === 'awaiting_approval' || layout.status === 'awaiting_input'
  const clock = useElapsed(message.id, running, runStarted(message))
  const label = `${layout.summary}${running ? '…' : ''}`
  return (
    <View className="min-w-0">
      <Pressable
        accessibilityRole="button"
        accessibilityLabel={[label, layout.failed && !running ? `${layout.failed} failed` : null, clock].filter(Boolean).join(', ')}
        accessibilityState={{ expanded: layout.work.length ? open : undefined, disabled: !layout.work.length }}
        disabled={!layout.work.length}
        onPress={() => setOpen((o) => !o)}
        className="min-h-8 flex-row items-center gap-2 active:opacity-60"
      >
        <View className="size-4 items-center justify-center">
          {running ? (
            <WorkDot running />
          ) : layout.work.length ? (
            <View style={{ transform: [{ rotate: open ? '90deg' : '0deg' }] }}>
              <Icon name="arrowRight2" size={13} color={colors.mutedForeground} />
            </View>
          ) : null}
        </View>
        {running ? (
          <Shimmer text={label} className="text-[13px]" />
        ) : (
          <Text numberOfLines={1} className={`shrink text-[13px] ${waiting ? 'font-noto-medium text-primary' : layout.status === 'failed' || layout.stalled ? 'text-destructive' : 'text-muted-foreground'}`}>
            {label}
          </Text>
        )}
        {running && layout.steps ? <Text className="text-[13px] text-muted-foreground/70">{layout.steps} {layout.steps === 1 ? 'step' : 'steps'}</Text> : null}
        {!running && layout.failed ? <Text className="text-[13px] text-destructive">{layout.failed} failed</Text> : null}
        {clock ? <Text className="text-[13px] text-muted-foreground/70 tabular-nums">{clock}</Text> : null}
      </Pressable>
      {open ? (
        <View accessibilityLabel="What the assistant did" className="mt-1 min-w-0">
          {/* the line the steps hang on */}
          <View className="absolute top-2 bottom-2 left-[7.5px] w-px bg-border" />
          {layout.work.map((item) =>
            item.type === 'note' ? (
              <View key={`n${item.index}`} className="py-1 pl-6">
                <Markdown text={item.text} variant="note" />
              </View>
            ) : (
              <StepRow key={item.toolCallId} step={item} part={message.parts[item.index]} />
            ),
          )}
        </View>
      ) : null}
    </View>
  )
}
