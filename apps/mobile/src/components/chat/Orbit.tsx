import { actionTitle, elapsedText, heldReason, promptHeading, promptsHere, type ChatPrompt } from '@orbit/assistant'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { router } from 'expo-router'
import { useEffect, useState } from 'react'
import { ScrollView, View } from 'react-native'

import { chatQueryKeys } from '../../chat-cache'
import * as assistant from '../../data/assistant-api'
import { markdownToText } from '../../data/markdown'
import type { MessageRecord } from '../../data/orbit'
import { useAssistantReady } from '../../hooks/assistant'
import { showError } from '../../hooks/chat'
import { useOrbit } from '../../orbit-context'
import { useTheme } from '../../theme'
import { Button, Icon, Text } from '../../ui'
import { WorkDot } from '../assistant/WorkLog'

/** Orbit, the assistant: its sparkle on the accent, as on the web. */
export function OrbitMark({ size = 30 }: { size?: number }) {
  const { colors } = useTheme()
  return (
    <View accessibilityLabel="Orbit" className="items-center justify-center rounded-full bg-primary/12" style={{ width: size, height: size }}>
      <Icon name="magicStar" size={Math.round(size * 0.58)} color={colors.primary} />
    </View>
  )
}

/** Opens the assistant screen on a conversation. */
export function openInAssistant(conversationId: string) {
  router.push({ pathname: '/assistant', params: { conversation: conversationId } })
}

/** A call's arguments as label and value, as the web's approval lists them (ids stay ids on the phone). */
function CallLines({ input }: { input: unknown }) {
  if (!input || typeof input !== 'object' || Array.isArray(input)) return null
  const lines = Object.entries(input as Record<string, unknown>).filter(([, value]) => value !== null && value !== undefined && value !== '')
  if (lines.length === 0) return null
  return (
    <View className="gap-1 border-t border-border px-3 py-2">
      {lines.map(([key, value]) => (
        <View key={key} className="flex-row gap-3">
          <Text className="text-[12px] leading-[16px] text-muted-foreground">{key.replace(/_/g, ' ')}</Text>
          <Text className="flex-1 text-[12px] leading-[16px]">{typeof value === 'string' ? value : JSON.stringify(value)}</Text>
        </View>
      ))}
    </View>
  )
}

function PromptCard({ prompt }: { prompt: ChatPrompt }) {
  const { client, workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  const [busy, setBusy] = useState(false)
  const act = async (failure: string, write: () => Promise<void>) => {
    setBusy(true)
    try {
      await write()
    } catch (error) {
      showError(failure, error)
    } finally {
      setBusy(false)
      void queryClient.invalidateQueries({ queryKey: assistant.assistantKeys.chatPrompts(workspaceId) })
    }
  }
  const approve = (approved: boolean) => void act('Orbit did not get the answer', () => assistant.answerApprovals(client, workspaceId, prompt.conversation_id, approved))
  const reply = (to: 'channel' | 'private') => void act('The answer was not sent', () => assistant.replyHeld(client, workspaceId, prompt.run_id, to))
  return (
    <View accessibilityLabel={promptHeading(prompt)} className="rounded-lg border border-primary/40 bg-card">
      <View className="flex-row items-center gap-2 px-3 pt-2.5 pb-2">
        <OrbitMark size={20} />
        <Text numberOfLines={1} className="flex-1 font-noto-medium text-[13px] leading-[18px]">
          {promptHeading(prompt)}
        </Text>
        <Text className="text-[11px] leading-[14px] text-muted-foreground">Only you</Text>
      </View>
      {prompt.kind === 'approval'
        ? prompt.calls.map((call) => (
            <View key={call.id}>
              {prompt.calls.length > 1 ? <Text className="border-t border-border px-3 pt-2 font-noto-medium text-[12px]">{actionTitle(call.tool)}</Text> : null}
              <CallLines input={call.input} />
            </View>
          ))
        : null}
      {prompt.kind === 'held' ? (
        <View className="gap-1 border-t border-border px-3 py-2">
          <Text className="text-[12px] leading-[16px] text-muted-foreground">{heldReason}</Text>
          {/* the whole answer, as text: the member decides on what it says, so none of it is cut */}
          <ScrollView nestedScrollEnabled className="max-h-40">
            <Text className="text-[14px] leading-[20px] text-foreground/85">{markdownToText(prompt.text)}</Text>
          </ScrollView>
        </View>
      ) : null}
      {prompt.kind === 'input' ? <Text className="border-t border-border px-3 py-2 text-[12px] leading-[16px] text-muted-foreground">Answer it in the assistant, where Orbit shows the form.</Text> : null}
      <View className="flex-row flex-wrap items-center gap-2 border-t border-border px-3 py-2">
        {prompt.kind === 'approval' ? (
          <>
            <Button size="sm" label={prompt.calls.length > 1 ? 'Approve all' : 'Approve'} disabled={busy} onPress={() => approve(true)} />
            <Button size="sm" variant="ghost" label="Deny" disabled={busy} onPress={() => approve(false)} />
          </>
        ) : null}
        {prompt.kind === 'held' ? (
          <>
            <Button size="sm" label="Post in thread" disabled={busy} onPress={() => reply('channel')} />
            <Button size="sm" variant="ghost" label="Keep private" disabled={busy} onPress={() => reply('private')} />
          </>
        ) : null}
        {prompt.kind === 'input' ? (
          <Button size="sm" label="Continue in assistant" onPress={() => openInAssistant(prompt.conversation_id)} />
        ) : (
          <Button size="sm" variant="ghost" muted label="Open in assistant" onPress={() => openInAssistant(prompt.conversation_id)} />
        )}
      </View>
    </View>
  )
}

/** Seconds since `from` (milliseconds), ticking. */
function useSince(from: number | undefined): string | null {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    if (!from) return
    const timer = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(timer)
  }, [from])
  return from ? elapsedText(now - from) : null
}

/** Orbit at work on the member's question, as the web's `WorkingRow`: one quiet line with how long it has worked. */
function WorkingRow({ prompt, inChannel }: { prompt: ChatPrompt; inChannel: boolean }) {
  const since = useSince(prompt.started_at)
  const heading = `${promptHeading(prompt, { inChannel })}…`
  return (
    <View className="flex-row flex-wrap items-center gap-x-2 px-1">
      <View accessible accessibilityRole="summary" accessibilityLabel={[heading, since].filter(Boolean).join(', ')} className="min-h-8 shrink flex-row items-center gap-2">
        <OrbitMark size={20} />
        <WorkDot running />
        <Text numberOfLines={1} className="shrink text-[13px] leading-[18px] text-muted-foreground">
          {heading}
        </Text>
        {since ? <Text className="text-[12px] leading-[16px] text-muted-foreground/70">{since}</Text> : null}
      </View>
      <View className="ml-auto flex-row items-center">
        {inChannel && prompt.thread_root_id ? <Button size="sm" variant="ghost" muted label="View thread" onPress={() => router.push(`/chat/thread/${prompt.thread_root_id}`)} /> : null}
        <Button size="sm" variant="ghost" muted label="Open in assistant" onPress={() => openInAssistant(prompt.conversation_id)} />
      </View>
    </View>
  )
}

/**
 * The web's `ChatPrompts` above the composer: Orbit at work on the member's question, approvals, a question to answer
 * in the assistant, and answers held because not everyone here may see them. Only the member sees them; the live `assistant` signal refreshes them.
 */
export function ChatPrompts({ conversationId, threadRootId = null }: { conversationId: string; threadRootId?: string | null }) {
  const { client, workspaceId } = useOrbit()
  const ready = useAssistantReady()
  const prompts = useQuery({
    queryKey: assistant.assistantKeys.chatPrompts(workspaceId, conversationId),
    queryFn: () => assistant.chatPrompts(client, workspaceId, conversationId),
    enabled: ready,
  }).data
  const here = promptsHere(prompts ?? [], threadRootId)
  if (!ready || here.length === 0) return null
  return (
    <ScrollView className="max-h-[45%] grow-0" contentContainerClassName="gap-2 px-2 pb-2">
      {here.map((prompt) =>
        prompt.kind === 'working' ? <WorkingRow key={prompt.run_id} prompt={prompt} inChannel={threadRootId === null} /> : <PromptCard key={prompt.run_id} prompt={prompt} />,
      )}
    </ScrollView>
  )
}

const NO_NOTICES: MessageRecord[] = []

/**
 * Replies only the member sees (Orbit is off, a limit, a failure), above the composer until dismissed or the app
 * restarts: the web's ephemeral messages. In a thread, only its own.
 */
export function EphemeralNotices({ conversationId, threadRootId = null }: { conversationId: string; threadRootId?: string | null }) {
  const { workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  const key = chatQueryKeys.ephemeral(workspaceId, conversationId)
  const all = useQuery({ queryKey: key, queryFn: () => NO_NOTICES, staleTime: Infinity, gcTime: Infinity }).data ?? NO_NOTICES
  const notices = threadRootId === null ? all : all.filter((message) => message.thread_root_id === threadRootId)
  if (notices.length === 0) return null
  const dismiss = (id: string) => queryClient.setQueryData<MessageRecord[]>(key, (list = []) => list.filter((message) => message.id !== id))
  return (
    <View className="gap-1 px-2 pb-2">
      {notices.map((message) => (
        <View key={message.id} className="flex-row gap-2 rounded-lg bg-muted/50 px-3 py-2">
          {message.bot?.kind === 'assistant' ? <OrbitMark size={24} /> : null}
          <View className="flex-1 min-w-0 gap-0.5">
            <View className="flex-row items-center gap-2">
              <Text numberOfLines={1} className="shrink font-noto-medium text-[13px] leading-[18px]">
                {message.bot?.name ?? 'Orbit'}
              </Text>
              <Text className="flex-1 text-[11px] leading-[14px] text-muted-foreground">Only visible to you</Text>
              <Button size="sm" variant="ghost" muted label="Dismiss" onPress={() => dismiss(message.id)} />
            </View>
            <Text className="text-[14px] leading-[20px] text-foreground/85">{message.body}</Text>
          </View>
        </View>
      ))}
    </View>
  )
}
