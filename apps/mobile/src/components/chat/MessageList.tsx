import { useQuery, useQueryClient } from '@tanstack/react-query'
import { proxyHeaders } from '../../data/accounts'
import { applyChatActions, applyChatEvents, chatQueryKeys } from '../../chat-cache'
import { router } from 'expo-router'
import { type ReactElement, useEffect, useMemo, useRef, useState } from 'react'
import { FlatList, Platform, Pressable, Share, View } from 'react-native'

import { decodeMentions, mentionParts, emojiNames, hasReaction, hasShortcode, type MessageAction, messageActions, type MessageRow, type Person, quickReactions, type ThreadPages, toggleReaction, upsertThreadMessage, withEmoji } from '../../data/chat'
import * as chat from '../../data/chat-api'
import { dayLabel } from '../../data/format'
import { markdownToText } from '../../data/markdown'
import type { MessageRecord } from '../../data/orbit'
import { confirmAction, showError, useChatWrite, useCustomEmoji, useFollowedThreads, useIsBlocked, useIsChatAdmin, useSetBlocked } from '../../hooks/chat'

import { useOrbit } from '../../orbit-context'
import { useConversations, usePeople } from '../../queries'
import { type IconName, Spinner, Text } from '../../ui'
import type { ComposerState, PendingMessage } from './Composer'
import { Emoji, EmojiPicker } from './EmojiPicker'
import { type MessageHandlers, MessageItem, MessageMedia, Sticker } from './Message'
import { PersonSheet, ReportSheet } from './Safety'
import { ActionSheet, type SheetItem } from './Sheet'

export type ListRow = MessageRow | { type: 'pending'; key: string; pending: PendingMessage }

/**
 * The standard emoji names for `:name:` in bodies. Like the web, the emoji data loads the first time a shown body has a
 * shortcode (`sawShortcode`); the picker's copy of the same data counts too.
 */
function useEmojiNames() {
  const { session } = useOrbit()
  const seen = useRef(false)
  const [wanted, setWanted] = useState(false)
  const query = useQuery({ queryKey: chatQueryKeys.emojibase(session.server), queryFn: () => chat.emojibase(session.server, proxyHeaders(session.access)), staleTime: Infinity, gcTime: Infinity, retry: 1, enabled: wanted })
  useEffect(() => {
    if (seen.current && !wanted) setWanted(true)
  })
  const names = useMemo(() => (query.data ? emojiNames(query.data) : null), [query.data])
  return {
    names,
    sawShortcode: (body: string) => {
      if (!names && hasShortcode(body)) seen.current = true
    },
  }
}

/** Names and shown text for message rows: members by id, emoji shortcodes and mentions decoded, markdown flattened. */
export function useMessageText() {
  const people = usePeople()
  const conversations = useConversations()
  const emoji = useEmojiNames()
  const channels: Person[] = useMemo(() => (conversations.data ?? []).map((item) => ({ id: item.id, name: item.name })), [conversations.data])
  return {
    nameOf: (userId: string) => people.find((person) => person.id === userId)?.name ?? 'Unknown',
    text: (body: string) => {
      emoji.sawShortcode(body)
      return markdownToText(decodeMentions(withEmoji(body, emoji.names), people, channels))
    },
    parts: (shown: string) => mentionParts(shown, people, channels),
  }
}

const ACTION_LOOK: Record<MessageAction, { label: string; icon: IconName; destructive?: boolean }> = {
  reply: { label: 'Reply', icon: 'reply' },
  thread: { label: 'Reply in thread', icon: 'messages2' },
  copy: { label: Platform.OS === 'web' ? 'Copy text' : 'Copy or share text', icon: 'copy' },
  pin: { label: 'Pin', icon: 'pin' },
  unpin: { label: 'Unpin', icon: 'pinOff' },
  unread: { label: 'Mark as unread', icon: 'unread' },
  report: { label: 'Report', icon: 'flag' },
  block: { label: 'Block', icon: 'shieldCross', destructive: true },
  unblock: { label: 'Unblock', icon: 'unlock' },
  edit: { label: 'Edit', icon: 'edit' },
  delete: { label: 'Delete', icon: 'trash', destructive: true },
}

// iOS drops a focus that happens while the action sheet's Modal is still on screen, and it does not present a second
// Modal then: the picker stayed hidden and its invisible Modal blocked every touch.
const AFTER_SHEET = Platform.OS === 'web' ? 0 : 350

/**
 * The long-press sheet of a message and the reaction picker: quick reactions first, then the web's actions. Reactions
 * show at once and roll back when the server refuses them.
 */
export function useMessageSheet({ inThread, composer, loaded, onMarkedUnread }: { inThread: boolean; composer: ComposerState | null; loaded: readonly MessageRecord[]; onMarkedUnread?: () => void }) {
  const { user, workspaceId, client } = useOrbit()
  const queryClient = useQueryClient()
  const moderator = useIsChatAdmin()
  const run = useChatWrite()
  const words = useMessageText()
  const followed = useFollowedThreads()
  const customEmoji = useCustomEmoji()
  const [selected, setSelected] = useState<MessageRecord | null>(null)
  const [picking, setPicking] = useState<MessageRecord | null>(null)
  const [reporting, setReporting] = useState<MessageRecord | null>(null)
  const [person, setPerson] = useState<{ id: string; name: string } | null>(null)
  const isBlocked = useIsBlocked()
  const setBlocked = useSetBlocked()

  const put = (message: MessageRecord) => {
    applyChatActions(queryClient, workspaceId, [{ kind: 'upsert-message', conversationId: message.conversation_id, message }])
    const rootId = message.thread_root_id ?? message.id
    queryClient.setQueryData<ThreadPages>(chatQueryKeys.thread(workspaceId, rootId), (data) => data && upsertThreadMessage(data, message))
  }

  const react = (message: MessageRecord, emoji: string) => {
    const on = !hasReaction(message, emoji, user.id)
    put(toggleReaction(message, emoji, user.id))
    chat.react(client, workspaceId, message.id, emoji, on).then(
      ({ result, events }) => {
        applyChatEvents(queryClient, workspaceId, events)
        put(result)
      },
      (error) => {
        put(message)
        showError('Could not update the reaction', error)
      },
    )
  }

  const remove = async (message: MessageRecord) => {
    const confirmed = await confirmAction('Delete message?', message.reply_count > 0 ? 'The replies stay in the thread. This cannot be undone.' : 'This cannot be undone.', 'Delete')
    if (confirmed) await run('Could not delete the message', (client, workspaceId) => chat.deleteMessage(client, workspaceId, message.id))
  }

  const copy = (message: MessageRecord) => {
    const text = words.text(message.body)
    if (Platform.OS === 'web') void navigator.clipboard.writeText(text)
    else void Share.share({ message: text })
  }

  const runAction = (action: MessageAction, message: MessageRecord) => {
    switch (action) {
      case 'reply':
        return composer?.reply(message, AFTER_SHEET)
      case 'thread':
        return router.push(`/chat/thread/${message.thread_root_id ?? message.id}`)
      case 'copy':
        return copy(message)
      case 'pin':
      case 'unpin':
        return void run(action === 'pin' ? 'Could not pin the message' : 'Could not unpin the message', (client, workspaceId) => chat.setPinned(client, workspaceId, message.id, action === 'pin'))
      case 'unread':
        onMarkedUnread?.()
        return void run('Could not mark as unread', (client, workspaceId) => chat.markUnread(client, workspaceId, message.id))
      case 'report':
        return void setTimeout(() => setReporting(message), AFTER_SHEET)
      case 'block':
      case 'unblock':
        return void setBlocked({ id: message.author_id, name: words.nameOf(message.author_id) }, action === 'block')
      case 'edit':
        return composer?.edit(message, AFTER_SHEET)
      case 'delete':
        return void remove(message)
    }
  }

  const items: SheetItem[] = selected
    ? messageActions(selected, user.id, moderator, { inThread, canWrite: composer !== null, authorBlocked: isBlocked(selected.author_id) }).map((action) => ({ key: action, ...ACTION_LOOK[action], onPress: () => runAction(action, selected) }))
    : []
  const quick = quickReactions(loaded, user.id, customEmoji, 5)

  const sheet = (
    <>
      <ActionSheet
        visible={selected !== null}
        items={items}
        onClose={() => setSelected(null)}
        header={
          selected && !selected.deleted && selected.kind === 'message' ? (
            <QuickReactions
              emojis={quick}
              onReact={(emoji) => {
                react(selected, emoji)
                setSelected(null)
              }}
              onMore={() => {
                const message = selected
                setSelected(null)
                setTimeout(() => setPicking(message), AFTER_SHEET)
              }}
            />
          ) : undefined
        }
      />
      <EmojiPicker visible={picking !== null} onPick={(emoji) => picking && react(picking, emoji)} onClose={() => setPicking(null)} />
      <ReportSheet message={reporting} onClose={() => setReporting(null)} />
      <PersonSheet person={person} onClose={() => setPerson(null)} />
    </>
  )

  const handlers: MessageHandlers = {
    ...words,
    onLongPress: (message) => {
      if (message.kind === 'message') setSelected(message)
    },
    onReact: react,
    onSwipeReply: composer ? (message) => composer.reply(message) : undefined,
    onAddReaction: setPicking,
    threadUnread: (rootId) => followed.data?.some((thread) => thread.root.id === rootId && thread.state.following && thread.state.unread_replies > 0) ?? false,
    onOpenThread: inThread ? undefined : (message) => router.push(`/chat/thread/${message.id}`),
    isBlocked,
    onOpenPerson: (message) => {
      if (!message.bot && message.author_id !== user.id) setPerson({ id: message.author_id, name: words.nameOf(message.author_id) })
    },
  }

  return { sheet, handlers }
}

function QuickReactions({ emojis, onReact, onMore }: { emojis: string[]; onReact: (emoji: string) => void; onMore: () => void }) {
  return (
    <View className="flex-row justify-around gap-2 px-2 pt-1 pb-3 border-b border-border">
      {emojis.map((emoji) => (
        <Pressable key={emoji} accessibilityRole="button" accessibilityLabel={`React with ${emoji}`} onPress={() => onReact(emoji)} className="size-11 items-center justify-center rounded-full bg-secondary active:bg-muted">
          <Emoji value={emoji} size={24} />
        </Pressable>
      ))}
      <Pressable accessibilityRole="button" accessibilityLabel="More reactions" onPress={onMore} className="size-11 items-center justify-center rounded-full bg-secondary active:bg-muted">
        <Text className="text-[20px] text-muted-foreground">+</Text>
      </Pressable>
    </View>
  )
}

function DayChip({ label }: { label: string }) {
  return (
    <View accessibilityRole="header" accessibilityLabel={label} className="items-center py-2">
      <View className="px-3 py-0.5 rounded-full border border-border bg-card">
        <Text className="font-noto-medium text-[12px] leading-[16px] text-muted-foreground">{label}</Text>
      </View>
    </View>
  )
}

/** The web `NewLine`: where the unread messages start, a pink square, "New" and a pink hairline. */
function NewLine() {
  return (
    <View accessibilityRole="header" accessibilityLabel="New messages" className="flex-row items-center gap-2 px-4 py-1">
      <View className="size-1.5 bg-primary" />
      <Text className="font-noto-semibold text-[12px] leading-[16px] text-primary">New</Text>
      <View className="flex-1 h-px bg-primary" />
    </View>
  )
}

/**
 * The messages, newest at the bottom (an inverted list: `rows` come newest first). Reaching the top loads older pages;
 * reaching the bottom loads newer ones when the list does not start at the present (a search result).
 */
export function MessageList({
  rows,
  handlers,
  highlightedId,
  loadingOlder,
  loadingNewer,
  onOlder,
  onNewer,
  start,
  end,
  fromTop = false,
}: {
  rows: readonly ListRow[]
  handlers: MessageHandlers
  highlightedId?: string
  loadingOlder: boolean
  loadingNewer?: boolean
  onOlder: () => void
  onNewer?: () => void
  /** Above the oldest message: the conversation start or the thread root. */
  start?: ReactElement
  /** Under the newest message. */
  end?: ReactElement
  /** A short list sits at the top (a thread), not at the composer. */
  fromTop?: boolean
}) {
  const list = useRef<FlatList<ListRow>>(null)
  const highlightIndex = highlightedId ? rows.findIndex((row) => row.type === 'message' && row.message.id === highlightedId) : -1
  return (
    <FlatList
      ref={list}
      inverted
      data={rows}
      keyExtractor={(row) => row.key}
      keyboardShouldPersistTaps="handled"
      keyboardDismissMode="interactive"
      // the list is flipped: `flex-end` is the top of the screen
      contentContainerClassName={`pt-5 ${fromTop ? 'grow justify-end' : ''}`}
      initialScrollIndex={highlightIndex > 0 ? highlightIndex : undefined}
      onScrollToIndexFailed={({ index, averageItemLength }) => {
        list.current?.scrollToOffset({ offset: index * averageItemLength, animated: false })
        setTimeout(() => list.current?.scrollToIndex({ index, viewPosition: 0.5, animated: false }), 100)
      }}
      onEndReached={onOlder}
      onEndReachedThreshold={0.5}
      onStartReached={onNewer}
      onStartReachedThreshold={0.5}
      ListHeaderComponent={loadingNewer ? <View className="p-4"><Spinner /></View> : end}
      ListFooterComponent={loadingOlder ? <View className="p-4"><Spinner /></View> : start}
      renderItem={({ item }) => {
        if (item.type === 'day') return <DayChip label={dayLabel(item.at)} />
        if (item.type === 'new') return <NewLine />
        if (item.type === 'pending') return <PendingRow pending={item.pending} text={handlers.text} />
        return <MessageItem message={item.message} groupStart={item.groupStart} highlighted={item.message.id === highlightedId} handlers={handlers} />
      }}
    />
  )
}

function PendingRow({ pending, text }: { pending: PendingMessage; text: (body: string) => string }) {
  return (
    <View className="pr-3 pl-12.5 py-0.5 opacity-50">
      {pending.body ? <Text className="text-[14px] leading-[21px]">{text(pending.body)}</Text> : null}
      {pending.files > 0 ? <Text className="text-[12px] text-muted-foreground">Sending {pending.files === 1 ? '1 file' : `${pending.files} files`}…</Text> : null}
      {pending.sticker ? <Sticker url={pending.sticker.url} name={pending.sticker.name} /> : null}
      {pending.media ? <MessageMedia media={pending.media} /> : null}
    </View>
  )
}
