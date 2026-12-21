import { useChat } from '@ai-sdk/react'
import { ApiProblem } from '@orbit/api/problem'
import { outgoingMessage, quotaNotice, runStatus, shouldContinue, showsRunError, type AskUserAnswer } from '@orbit/assistant'
import { useQueryClient } from '@tanstack/react-query'
import type { UIMessage } from 'ai'
import { fetch as expoFetch } from 'expo/fetch'
import { router, useLocalSearchParams } from 'expo-router'
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { Alert, AppState, Pressable, ScrollView, View } from 'react-native'
import { useSafeAreaInsets } from 'react-native-safe-area-context'

import { Composer } from '../components/assistant/Composer'
import { MessageList, type MessageActions } from '../components/assistant/MessageList'
import { selectConversation, setFirstMessage, takeFirstMessage, useSelectedConversation } from '../components/assistant/store'
import { sessionHeaders } from '../data/accounts'
import { type AssistantConversationDetail, assistantKeys, assistantTransport, cancelRun, pageContext, problemMessage, refreshAfterUndo, undoCall, uploadAssistantFile } from '../data/assistant-api'
import { useAssistantStatus, useConversation, useConversations, useCreateConversation, useDeleteConversation } from '../hooks/assistant'
import { isGuestRole } from '../data/guest'
import { useOrbit } from '../orbit-context'
import { useTheme } from '../theme'
import { EmptyState, Icon, IconButton, KeyboardSpace, PickerSheet, Spinner, Text } from '../ui'

function ChatView({ conversationId, detail, from, onReload }: { conversationId: string; detail: AssistantConversationDetail; from: string; onReload: () => void }) {
  const { client, session, workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  // read for each request: a refreshed session is picked up
  const sessionRef = useRef(session)
  sessionRef.current = session
  const transport = useMemo(
    () =>
      assistantTransport({
        server: session.server,
        headers: () => sessionHeaders(sessionRef.current),
        workspaceId,
        conversationId,
        context: () => pageContext(from),
        fetch: expoFetch as unknown as typeof globalThis.fetch,
      }),
    [session.server, workspaceId, conversationId, from],
  )
  const chat = useChat({
    id: conversationId,
    messages: detail.messages as unknown as UIMessage[],
    transport,
    resume: detail.active_run !== null && detail.active_run.status === 'running',
    // a phone renders the list at most every 50 ms while tokens stream, not on each one
    throttle: 50,
    sendAutomaticallyWhen: shouldContinue,
    // the list's titles and order change as answers end, and so does the count of this month's messages
    onFinish: () => {
      void queryClient.invalidateQueries({ queryKey: assistantKeys.conversations(workspaceId) })
      void queryClient.invalidateQueries({ queryKey: assistantKeys.status(workspaceId) })
      // a draft the run changed: its reader opens it fresh next time (open, it keeps what the member types)
      void queryClient.invalidateQueries({ queryKey: ['mail', workspaceId, 'draft'], refetchType: 'none' })
    },
    onError: () => void queryClient.invalidateQueries({ queryKey: assistantKeys.status(workspaceId) }),
  })
  const { sendMessage, status, addToolApprovalResponse, addToolOutput } = chat
  useEffect(() => {
    const first = takeFirstMessage(conversationId)
    if (first !== undefined) void sendMessage(outgoingMessage(first.text, first.files))
  }, [sendMessage, conversationId])

  const last = chat.messages.at(-1)
  const lastStatus = last?.role === 'assistant' ? runStatus(last) : null
  const waitingFor = lastStatus === 'awaiting_approval' ? 'approval' : lastStatus === 'awaiting_input' ? 'input' : null
  const busy = status === 'submitted' || status === 'streaming'
  // the system ends the stream while the app is away: back in front, load the run as it is now
  const following = useRef({ busy, running: lastStatus === 'running', onReload })
  following.current = { busy, running: lastStatus === 'running', onReload }
  useEffect(() => {
    const subscription = AppState.addEventListener('change', (state) => {
      const { busy: live, running, onReload: reload } = following.current
      if (state === 'active' && running && !live) reload()
    })
    return () => subscription.remove()
  }, [])

  const actions: MessageActions = useMemo(
    () => ({
      approve: (reply) => void addToolApprovalResponse(reply),
      answer: (toolCallId: string, answer: AskUserAnswer) => void addToolOutput({ tool: 'ask_user', toolCallId, output: answer }),
      reply: (text: string, data?: Record<string, unknown> | null) => void sendMessage({ text: data ? `${text}\n\n${JSON.stringify(data)}` : text }),
      undo: async (runId: string, toolCallId: string) => {
        await undoCall(client, workspaceId, runId, toolCallId)
        void refreshAfterUndo(queryClient, workspaceId)
      },
    }),
    [addToolApprovalResponse, addToolOutput, sendMessage, client, workspaceId, queryClient],
  )

  const scroller = useRef<React.ComponentRef<typeof ScrollView>>(null)
  const pinned = useRef(true)
  const upload = useCallback((part: Blob) => uploadAssistantFile(client, workspaceId, part), [client, workspaceId])

  const stop = async () => {
    await cancelRun(client, workspaceId, conversationId).catch(() => undefined)
    // a parked run has no open stream to end: load the conversation as it is now
    if (!busy) onReload()
  }

  return (
    <>
      <ScrollView
        ref={scroller}
        className="flex-1"
        contentContainerClassName="px-4 py-4"
        keyboardShouldPersistTaps="handled"
        keyboardDismissMode="interactive"
        scrollEventThrottle={64}
        onScroll={({ nativeEvent: { contentOffset, contentSize, layoutMeasurement } }) => {
          pinned.current = contentSize.height - contentOffset.y - layoutMeasurement.height < 48
        }}
        onContentSizeChange={() => {
          if (pinned.current) scroller.current?.scrollToEnd({ animated: false })
        }}
      >
        <MessageList messages={chat.messages} actions={actions} live={busy} />
        {status === 'submitted' ? <View className="mt-4 self-start"><Spinner /></View> : null}
        {chat.error && !showsRunError(chat.messages) ? <Text accessibilityRole="alert" className="mt-4 text-[12px] text-destructive">{problemMessage(chat.error)}</Text> : null}
      </ScrollView>
      <View className="px-3 pt-1 pb-3">
        <QuotaNotice />
        <Composer busy={busy} waitingFor={waitingFor} upload={upload} onStop={() => void stop()} onSend={(text, files) => void sendMessage(outgoingMessage(text, files))} />
      </View>
    </>
  )
}

/** A quiet line above the composer from 80 % of the monthly limit, as on the web; at the limit, why messages are refused. */
function QuotaNotice() {
  const text = quotaNotice(useAssistantStatus().data?.quota)
  return text ? <Text className="px-1 pb-2 text-[12px] leading-[17px] text-muted-foreground">{text}</Text> : null
}

function NewChat() {
  const { colors } = useTheme()
  const { client, workspaceId } = useOrbit()
  const create = useCreateConversation()
  const queryClient = useQueryClient()
  return (
    <>
      <View className="flex-1 justify-end gap-1 px-5 pb-6">
        <View className="mb-2">
          <Icon name="magicStar" size={20} color={colors.primary} />
        </View>
        <Text accessibilityRole="header" className="font-noto-medium text-[17px]">What should we do?</Text>
        <Text className="text-[14px] leading-[21px] text-muted-foreground">Find, change or write tasks, docs and mail. Risky changes wait for your approval.</Text>
        {create.error ? <Text accessibilityRole="alert" className="mt-2 text-[12px] text-destructive">{problemMessage(create.error)}</Text> : null}
      </View>
      <View className="px-3 pt-1 pb-3">
        <QuotaNotice />
        <Composer
          autoFocus
          busy={create.isPending}
          upload={(part) => uploadAssistantFile(client, workspaceId, part)}
          onSend={(text, files) =>
            create.mutate(undefined, {
              onSuccess: (conversation) => {
                queryClient.setQueryData<AssistantConversationDetail>(assistantKeys.conversation(workspaceId, conversation.id), { conversation, messages: [], active_run: null })
                setFirstMessage(conversation.id, { text, files })
                selectConversation(workspaceId, conversation.id)
              },
            })
          }
        />
      </View>
    </>
  )
}

function Conversation({ conversationId, from }: { conversationId: string; from: string }) {
  const { workspaceId } = useOrbit()
  const query = useConversation(conversationId)
  const [nonce, setNonce] = useState(0)
  const reload = useCallback(() => {
    void query.refetch().then(() => setNonce((n) => n + 1))
  }, [query])
  // deleted on another device, or a link to one that is gone: a new chat
  const gone = query.error instanceof ApiProblem && query.error.status === 404
  useEffect(() => {
    if (gone) selectConversation(workspaceId, null)
  }, [gone, workspaceId])
  if (query.isError) return <Text accessibilityRole="alert" className="flex-1 px-5 py-6 text-[14px] text-muted-foreground">{problemMessage(query.error)}</Text>
  if (!query.data) return <View className="flex-1 items-center justify-center"><Spinner /></View>
  return <ChatView key={`${conversationId}-${nonce}`} conversationId={conversationId} detail={query.data} from={from} onReload={reload} />
}

/** The list of past conversations; a press opens one. The trash button deletes it. */
function ConversationSheet({ visible, onClose, current }: { visible: boolean; onClose: () => void; current: string | null }) {
  const { colors } = useTheme()
  const { workspaceId } = useOrbit()
  const list = useConversations(visible).data ?? []
  const remove = useDeleteConversation()
  return (
    <PickerSheet
      visible={visible}
      title="Conversations"
      options={list.map((conversation) => ({
        key: conversation.id,
        label: conversation.title || 'New chat',
        selected: conversation.id === current,
        trailing: (
          <IconButton
            icon="trash"
            label={`Delete ${conversation.title || 'New chat'}`}
            color={colors.mutedForeground}
            onPress={() =>
              Alert.alert(`Delete ${conversation.title || 'New chat'}?`, 'The conversation and its files are deleted. This cannot be undone.', [
                { text: 'Cancel', style: 'cancel' },
                {
                  text: 'Delete',
                  style: 'destructive',
                  onPress: () =>
                    remove.mutate(conversation.id, {
                      onSuccess: () => {
                        if (conversation.id === current) selectConversation(workspaceId, null)
                      },
                    }),
                },
              ])
            }
          />
        ),
      }))}
      onSelect={(id) => {
        onClose()
        selectConversation(workspaceId, id)
      }}
      onClose={onClose}
    />
  )
}

/**
 * The assistant as a sheet over the screen it opened from: that screen is its context. It works only while the
 * assistant is ready for this member; settings explain why it is not.
 */
export default function AssistantScreen() {
  const { colors } = useTheme()
  const insets = useSafeAreaInsets()
  const { from, conversation } = useLocalSearchParams<{ from?: string; conversation?: string }>()
  const { workspace, workspaceId } = useOrbit()
  const guest = isGuestRole(workspace.role)
  const status = useAssistantStatus(!guest)
  const ready = status.data?.state === 'ready' && !guest
  // a link to a run (an automation notice, an answer in chat) opens its conversation from the first frame; the list
  // can switch away from it later
  const applied = useRef<string | null>(null)
  useEffect(() => {
    if (conversation && applied.current !== conversation) {
      applied.current = conversation
      selectConversation(workspaceId, conversation)
    }
  }, [conversation, workspaceId])
  const selected = useSelectedConversation(workspaceId)
  const conversationId = conversation && applied.current !== conversation ? conversation : selected
  const query = useConversation(conversationId)
  // the list, reloaded as each answer ends, has the name the model gives a new conversation while it answers
  const listed = useConversations(ready && conversationId !== null).data?.find((c) => c.id === conversationId)
  const [listing, setListing] = useState(false)
  const title = conversationId ? listed?.title || query.data?.conversation.title || 'New chat' : 'New chat'
  const context = from ?? '/'
  return (
    <View className="flex-1 bg-background" style={{ paddingBottom: insets.bottom }}>
      <View className="h-12 flex-row items-center gap-1 border-b border-border px-2">
        <Pressable
          accessibilityRole="button"
          accessibilityLabel={`Conversations, ${title}`}
          onPress={() => setListing(true)}
          className="h-9 min-w-0 shrink flex-row items-center gap-1 rounded-lg px-2 active:bg-muted"
        >
          <Text accessibilityRole="header" numberOfLines={1} className="shrink font-noto-semibold text-[15px]">
            {title}
          </Text>
          <Icon name="chevronDown" size={16} color={colors.mutedForeground} />
        </Pressable>
        <View className="flex-1" />
        <IconButton icon="plus" label="New chat" size={36} iconSize={18} color={colors.mutedForeground} onPress={() => selectConversation(workspaceId, null)} />
        <IconButton icon="settings" label="Assistant settings" size={36} iconSize={18} color={colors.mutedForeground} onPress={() => router.push('/settings/assistant')} />
        <IconButton icon="close" label="Close assistant" size={36} iconSize={18} color={colors.mutedForeground} onPress={() => router.back()} />
      </View>
      <KeyboardSpace className="flex-1">
        {!ready && !guest && (status.isPending || status.isError) ? (
          status.isPending ? (
            <View className="flex-1 items-center justify-center">
              <Spinner />
            </View>
          ) : (
            <Text accessibilityRole="alert" className="flex-1 px-5 py-6 text-[14px] text-muted-foreground">
              {problemMessage(status.error ?? undefined)}
            </Text>
          )
        ) : !ready ? (
          <EmptyState icon="magicStar" title="The assistant is off" description="An owner or admin turns it on in Settings → AI assistant." />
        ) : conversationId ? (
          <Conversation key={conversationId} conversationId={conversationId} from={context} />
        ) : (
          <NewChat />
        )}
      </KeyboardSpace>
      <ConversationSheet visible={listing} onClose={() => setListing(false)} current={conversationId} />
    </View>
  )
}
