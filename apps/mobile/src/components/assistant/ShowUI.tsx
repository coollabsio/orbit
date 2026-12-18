import type { Spec as RenderSpec } from '@json-render/core'
import { defineRegistry, JSONUIProvider, Renderer } from '@json-render/react-native'
import { catalog, dropUnknownActions, validateSpec, withDefaultOpen } from '@orbit/assistant'
import { type ReactNode, useMemo } from 'react'
import { Pressable, ScrollView, View } from 'react-native'

import { markdownToText } from '../../data/markdown'
import { Button, Text } from '../../ui'
import { AssistantChart } from './AssistantChart'
import { DocRef, MailThreadRef, openEntity, PersonRef, ProjectRef, TaskRef } from './refs'

const TONE: Record<string, { box: string; text: string }> = {
  neutral: { box: 'bg-muted', text: 'text-foreground' },
  info: { box: 'bg-primary/10', text: 'text-primary' },
  success: { box: 'bg-emerald-500/12', text: 'text-emerald-700 dark:text-emerald-400' },
  warning: { box: 'bg-amber-500/15', text: 'text-amber-700 dark:text-amber-400' },
  danger: { box: 'bg-destructive/10', text: 'text-destructive' },
}
const GAP = { sm: 'gap-1.5', md: 'gap-3', lg: 'gap-5' } as const

/** A Ref that runs its press through the view's handlers instead of its own link. */
function Bound({ onPress, children }: { onPress: () => void; children: ReactNode }) {
  return (
    <Pressable accessibilityRole="button" onPress={onPress} className="min-w-0 active:opacity-60">
      <View pointerEvents="none">{children}</View>
    </Pressable>
  )
}

// The catalog's components over the app's own. Actions run through the handlers of each view, so the registry's own
// actions do nothing.
const { registry } = defineRegistry(catalog, {
  components: {
    Stack: ({ props, children }) => <View className={`min-w-0 ${props.direction === 'horizontal' ? 'flex-row flex-wrap items-center' : ''} ${GAP[props.gap ?? 'md']}`}>{children}</View>,
    Card: ({ props, children }) => (
      <View className="min-w-0 gap-3 rounded-lg border border-border bg-card p-3">
        {props.title || props.description ? (
          <View className="gap-0.5">
            {props.title ? <Text className="font-noto-medium text-[14px]">{props.title}</Text> : null}
            {props.description ? <Text className="text-[12px] text-muted-foreground">{props.description}</Text> : null}
          </View>
        ) : null}
        {children}
      </View>
    ),
    Section: ({ props, children }) => (
      <View className="min-w-0 gap-2">
        <Text className="font-noto-medium text-[12px] text-muted-foreground">{props.title}</Text>
        {children}
      </View>
    ),
    Separator: () => <View className="h-px bg-border" />,
    Text: ({ props }) => <Text className={`text-[13px] leading-[19px] ${props.muted ? 'text-muted-foreground' : ''}`}>{props.content}</Text>,
    Markdown: ({ props }) => <Text className="text-[13px] leading-[19px]">{markdownToText(props.content)}</Text>,
    Badge: ({ props }) => {
      const tone = TONE[props.tone ?? 'neutral']
      return (
        <View className={`h-5 self-start justify-center rounded-full px-2 ${tone.box}`}>
          <Text className={`font-noto-medium text-[12px] ${tone.text}`}>{props.label}</Text>
        </View>
      )
    },
    KeyValue: ({ props }) => (
      <View className="gap-1.5">
        {props.items.map((item, i) => (
          <View key={i} className="flex-row gap-4">
            <Text className="w-24 text-[12px] text-muted-foreground">{item.label}</Text>
            <Text className="min-w-0 flex-1 text-[12px]">{item.value}</Text>
          </View>
        ))}
      </View>
    ),
    Stat: ({ props }) => (
      <View className="min-w-0">
        <Text className="text-[12px] text-muted-foreground">{props.label}</Text>
        <Text className="font-noto-semibold text-[20px] leading-[28px]">{props.value}</Text>
        {props.change ? <Text className={`text-[12px] ${props.tone === 'danger' ? 'text-destructive' : props.tone === 'success' ? 'text-emerald-700 dark:text-emerald-400' : 'text-muted-foreground'}`}>{props.change}</Text> : null}
      </View>
    ),
    Progress: ({ props }) => {
      const value = Math.max(0, Math.min(100, props.value))
      return (
        <View className="min-w-0 gap-1">
          {props.label ? (
            <View className="flex-row justify-between">
              <Text className="text-[12px] text-muted-foreground">{props.label}</Text>
              <Text className="text-[12px]">{`${Math.round(props.value)}%`}</Text>
            </View>
          ) : null}
          <View accessibilityRole="progressbar" accessibilityLabel={props.label ?? undefined} accessibilityValue={{ min: 0, max: 100, now: value }} className="h-1.5 overflow-hidden rounded-full bg-muted">
            <View className="h-full rounded-full bg-primary" style={{ width: `${value}%` }} />
          </View>
        </View>
      )
    },
    Table: ({ props }) => (
      <ScrollView horizontal>
        <View>
          <View className="flex-row">
            {props.columns.map((column) => <Text key={column.key} numberOfLines={1} className="w-28 py-1 pr-3 font-noto-medium text-[12px] text-muted-foreground">{column.label}</Text>)}
          </View>
          {props.rows.map((row, i) => (
            <View key={i} className="flex-row border-t border-border">
              {props.columns.map((column) => <Text key={column.key} className="w-28 py-1 pr-3 text-[12px]">{row[column.key] === null || row[column.key] === undefined ? '' : String(row[column.key])}</Text>)}
            </View>
          ))}
        </View>
      </ScrollView>
    ),
    Chart: ({ props }) => <AssistantChart spec={props} />,
    List: ({ props, children }) => (
      <View className="gap-1">
        {(Array.isArray(children) ? children : [children]).map((child, i) => (
          <View key={i} className="flex-row gap-2">
            <Text className="text-[13px] text-muted-foreground">{props.ordered ? `${i + 1}.` : '•'}</Text>
            <View className="min-w-0 flex-1">{child}</View>
          </View>
        ))}
      </View>
    ),
    Button: ({ props, emit }) => (
      <View className="self-start">
        <Button label={props.label} variant={props.variant === 'primary' ? 'primary' : 'outline'} size="sm" onPress={() => emit('press')} />
      </View>
    ),
    // every reference has a press (`withDefaultOpen`): its own link would skip the view's handlers
    TaskRef: ({ props, emit }) => <Bound onPress={() => emit('press')}><TaskRef id={props.taskId} /></Bound>,
    DocRef: ({ props, emit }) => <Bound onPress={() => emit('press')}><DocRef id={props.docId} /></Bound>,
    PersonRef: ({ props, emit }) => <Bound onPress={() => emit('press')}><PersonRef id={props.userId} /></Bound>,
    ProjectRef: ({ props, emit }) => <Bound onPress={() => emit('press')}><ProjectRef id={props.projectId} /></Bound>,
    MailThreadRef: ({ props, emit }) => <Bound onPress={() => emit('press')}><MailThreadRef id={props.threadId} /></Bound>,
  },
  actions: { open: async () => {}, reply: async () => {} },
})

/**
 * A show_ui view. The spec was checked by the server; it is checked again here, so a view saved before a catalog
 * change shows a note instead of breaking the message. `open` goes to the entity; `reply` sends a message back.
 */
export function ShowUI({ spec, onReply }: { spec: unknown; onReply: (text: string, data?: Record<string, unknown> | null) => void }) {
  const view = useMemo(() => dropUnknownActions(spec), [spec])
  const problem = useMemo(() => validateSpec(view), [view])
  const handlers = useMemo(
    () => ({
      open: (params: Record<string, unknown>) => openEntity(String(params.kind ?? ''), String(params.id ?? '')),
      reply: (params: Record<string, unknown>) => {
        if (typeof params.text === 'string' && params.text) onReply(params.text, (params.data as Record<string, unknown> | null) ?? null)
      },
    }),
    [onReply],
  )
  if (problem) return <Text className="text-[12px] text-muted-foreground">This view can no longer be shown.</Text>
  return (
    <JSONUIProvider registry={registry} handlers={handlers}>
      <Renderer spec={withDefaultOpen(view) as RenderSpec} registry={registry} includeStandard={false} />
    </JSONUIProvider>
  )
}
