import { File, Paths } from 'expo-file-system'
import { type ReactNode, useMemo, useRef, useState } from 'react'
import { Animated, Image, PanResponder, Platform, Pressable, Share, useWindowDimensions, View } from 'react-native'
import { sessionHeaders } from '../../data/accounts'
import { Modal } from '../../ui/Modal'
import { useSafeAreaInsets } from 'react-native-safe-area-context'

import { assistantConversationOf, fileSize, fitSize, hasReaction, isImage, mediaLabel, type TextPart } from '../../data/chat'
import type { ChatFileRecord, ChatMediaBody } from '../../data/chat-api'
import { relativeAgo, timeOfDay } from '../../data/format'
import type { MessageRecord } from '../../data/orbit'
import { showError, useServerImage } from '../../hooks/chat'
import { useOrbit } from '../../orbit-context'
import { cssColors, useTheme } from '../../theme'
import { Avatar, Button, Icon, IconButton, Spinner, Text } from '../../ui'
import { ChatImage } from './ChatImage'
import { Emoji } from './EmojiPicker'
import { LinkCards } from './LinkCards'
import { openInAssistant, OrbitMark } from './Orbit'

/** What a message row needs from the screen: names, the shown text of a body, and what a tap does. */
export interface MessageHandlers {
  nameOf: (userId: string) => string
  /** A stored body as shown: mentions as names, markdown as plain text. */
  text: (body: string) => string
  /** Shown text split at its mentions, which the row marks as the web does. */
  parts: (shown: string) => TextPart[]
  onLongPress: (message: MessageRecord) => void
  onReact: (message: MessageRecord, emoji: string) => void
  /** A swipe to the left quotes the message in the composer. Absent when you cannot write here. */
  onSwipeReply?: (message: MessageRecord) => void
  onAddReaction: (message: MessageRecord) => void
  /** A thread you follow has unread replies: its summary gets the web's pink square and a bold count. */
  threadUnread?: (rootId: string) => boolean
  /** Absent in a thread: its replies have no thread of their own. */
  onOpenThread?: (message: MessageRecord) => void
  /** You blocked this person: their messages start collapsed. */
  isBlocked: (userId: string) => boolean
  /** A tap on the author's avatar or name: the person's sheet. */
  onOpenPerson: (message: MessageRecord) => void
}

/**
 * One message at phone size, like the web: a 30px avatar, name and time when it starts a group, the text, files,
 * reactions and the thread summary. A long press opens the action sheet.
 */
export function MessageItem({ message, groupStart, highlighted = false, handlers }: { message: MessageRecord; groupStart: boolean; highlighted?: boolean; handlers: MessageHandlers }) {
  const { colors, scheme } = useTheme()
  const { user } = useOrbit()
  const [revealed, setRevealed] = useState(false)
  const author = handlers.nameOf(message.author_id)
  // Orbit answers as itself; its message's author is the member who asked
  const orbit = message.bot?.kind === 'assistant'
  const openConversation = assistantConversationOf(message, user.id)
  // the web's `data-mentioned` row: it mentions you, `@channel` or `@here`
  const mentioned = message.mentions.user_ids.includes(user.id) || message.mentions.channel || message.mentions.here

  if (message.kind !== 'message') {
    const what = message.kind === 'join' ? 'joined' : message.kind === 'leave' ? 'left' : 'pinned a message'
    return (
      // the web `SystemRow`: the name a little brighter, the time 8px after the text
      <Text className="text-[12px] leading-[16px] px-4 py-1 text-muted-foreground">
        <Text className="font-noto-medium text-[12px] leading-[16px] text-foreground/80">{author}</Text> {what}
        <Text className="text-[12px] leading-[16px] text-muted-foreground">{'  '}{timeOfDay(message.created_at)}</Text>
      </Text>
    )
  }

  if (!revealed && !message.bot && handlers.isBlocked(message.author_id)) {
    return (
      <Pressable
        accessibilityRole="button"
        accessibilityLabel="Message from a person you blocked"
        accessibilityHint="Shows the message"
        onPress={() => setRevealed(true)}
        onLongPress={() => handlers.onLongPress(message)}
        delayLongPress={350}
        className={`flex-row items-center gap-2 px-3 py-1 active:bg-muted ${groupStart ? 'mt-2' : 'mt-0'}`}
      >
        <View className="w-7.5 items-center">
          <Icon name="eyeSlash" size={16} color={colors.mutedForeground} />
        </View>
        <Text className="flex-1 text-[13px] leading-[20px] text-muted-foreground">Message from a person you blocked</Text>
        <Text className="font-noto-medium text-[12px] leading-[16px] text-muted-foreground">Show</Text>
      </Pressable>
    )
  }

  const body = message.deleted ? 'Message deleted.' : handlers.text(message.body)
  const { onSwipeReply } = handlers
  const row = (
    <Pressable
      onLongPress={() => handlers.onLongPress(message)}
      delayLongPress={350}
      accessibilityHint="Long press for actions"
      className={`${highlighted ? 'bg-primary/12' : mentioned ? 'bg-primary/8' : ''} ${groupStart ? 'mt-2' : 'mt-0'}`}
    >
      {message.reply_to ? <Quote author={handlers.nameOf(message.reply_to.author_id)} body={mediaLabel(message.reply_to) ?? handlers.text(message.reply_to.body)} /> : null}
      <View className={`flex-row gap-2 px-3 pb-0.5 ${groupStart ? 'pt-1' : 'pt-0.5'}`}>
        <View className="w-7.5 pt-0.5">
          {groupStart && orbit ? (
            <OrbitMark size={30} />
          ) : groupStart ? (
            <Pressable accessibilityRole="button" accessibilityLabel={`Open ${author}`} onPress={() => handlers.onOpenPerson(message)}>
              <Avatar id={message.author_id} name={author} size={30} />
            </Pressable>
          ) : null}
        </View>
        <View className="flex-1 min-w-0">
          {groupStart ? (
            <View className="flex-row items-baseline gap-2">
              {orbit ? (
                <>
                  <Text className="font-noto-medium text-[14px] leading-[20px]">Orbit</Text>
                  <Text numberOfLines={1} className="shrink text-[12px] leading-[16px] text-muted-foreground">
                    asked by {author}
                  </Text>
                </>
              ) : (
                <Text numberOfLines={1} accessibilityRole="button" onPress={() => handlers.onOpenPerson(message)} className="font-noto-medium text-[14px] leading-[20px] shrink">
                  {author}
                </Text>
              )}
              <Text className="text-[12px] leading-[16px] text-muted-foreground">{timeOfDay(message.created_at)}</Text>
              {message.pinned ? <Icon name="pinTack" size={12} color={colors.mutedForeground} /> : null}
            </View>
          ) : null}
          {message.forwarded ? (
            <View className="flex-row items-center gap-1">
              <Icon name="forward" size={12} color={colors.mutedForeground} />
              <Text className="text-[12px] leading-[16px] text-muted-foreground">Forwarded from {handlers.nameOf(message.forwarded.author_id)}</Text>
            </View>
          ) : null}
          {body ? (
            <Text className={`text-[14px] leading-[21px] ${message.deleted ? 'text-muted-foreground' : 'text-foreground/85'}`}>
              {message.deleted
                ? body
                : handlers.parts(body).map((part, index) =>
                    part.orbit ? (
                      // Orbit, the assistant, as the web's chip: its mark where the "@" was, on the mention's tint
                      <Text key={index} accessibilityLabel="@Orbit" className={`font-noto-medium text-[14px] leading-[21px] text-primary ${scheme === 'dark' ? 'bg-primary/20' : 'bg-primary/12'}`}>
                        <Icon name="magicStar" size={13} color={colors.primary} />
                        {part.text.slice(1)}
                      </Text>
                    ) : part.mention ? (
                      // the web's mention: primary text on a primary tint (`bg-primary/10`, `dark:bg-primary/20`)
                      <Text key={index} className={`font-noto-medium text-[14px] leading-[21px] text-primary ${scheme === 'dark' ? 'bg-primary/20' : 'bg-primary/10'}`}>
                        {part.text}
                      </Text>
                    ) : (
                      part.text
                    ),
                  )}
              {message.edited_at && !message.deleted ? <Text className="text-[11px] text-muted-foreground"> (edited)</Text> : null}
            </Text>
          ) : null}
          {message.deleted ? null : <LinkCards body={message.body} />}
          {message.sticker ? <Sticker url={message.sticker.url} name={message.sticker.name} /> : message.sticker_id && !message.deleted ? <Text className="text-[12px] text-muted-foreground">Sticker was deleted</Text> : null}
          {message.media && !message.deleted ? <MessageMedia media={message.media} /> : null}
          {!message.deleted && message.attachments.length > 0 ? <Attachments files={message.attachments} hasText={body !== ''} /> : null}
          {openConversation ? (
            <View className="mt-1 flex-row">
              <Button size="sm" variant="outline" icon="magicStar" label="Open in assistant" onPress={() => openInAssistant(openConversation)} />
            </View>
          ) : null}
          {!message.deleted && message.reactions.length > 0 ? (
            <View className="flex-row flex-wrap gap-1 mt-1">
              {message.reactions.map((reaction) => {
                const own = hasReaction(message, reaction.emoji, user.id)
                return (
                  <Pressable
                    key={reaction.emoji}
                    accessibilityRole="button"
                    accessibilityState={{ selected: own }}
                    accessibilityLabel={`${reaction.emoji} ${reaction.user_ids.length}, ${reaction.user_ids.map(handlers.nameOf).join(', ')} reacted`}
                    onPress={() => handlers.onReact(message, reaction.emoji)}
                    onLongPress={() => handlers.onLongPress(message)}
                    className={`h-6.5 min-w-11 flex-row items-center justify-center gap-1 px-2 rounded-full border ${own ? 'border-primary/40 bg-primary/10' : 'border-border bg-muted/50'} active:scale-97`}
                  >
                    <Emoji value={reaction.emoji} size={16} />
                    <Text className={`font-noto-medium text-[12px] leading-[16px] ${own ? 'text-foreground' : 'text-muted-foreground'}`}>{reaction.user_ids.length}</Text>
                  </Pressable>
                )
              })}
              <Pressable
                accessibilityRole="button"
                accessibilityLabel="Add reaction"
                onPress={() => handlers.onAddReaction(message)}
                className="h-6.5 w-8.5 items-center justify-center rounded-full border border-border active:bg-muted"
              >
                <Icon name="smile" size={14} color={colors.mutedForeground} />
              </Pressable>
            </View>
          ) : null}
          {message.reply_count > 0 && handlers.onOpenThread ? <ReplySummary message={message} handlers={handlers} /> : null}
        </View>
      </View>
    </Pressable>
  )
  return onSwipeReply && !message.deleted ? <SwipeToReply onReply={() => onSwipeReply(message)}>{row}</SwipeToReply> : row
}

/** The web `MessageQuote`: a bent guide from the avatar column to the quoted author and the start of their text. */
function Quote({ author, body }: { author: string; body: string }) {
  return (
    <View className="flex-row items-center gap-2 px-3 pt-1">
      <View className="w-7.5 items-end self-end">
        <View className="w-[19px] h-2.5 -mr-1 rounded-tl-sm border-t-2 border-l-2 border-border" />
      </View>
      <Text numberOfLines={1} className="text-[12px] flex-1 leading-[20px] text-muted-foreground">
        <Text className="font-noto-medium text-[12px] text-foreground/90">{author} </Text>
        {body}
      </Text>
    </View>
  )
}

/** How far a row must slide to reply: past it the reply icon is fully shown. */
const REPLY_AT = 56

/**
 * Slide a message to the left to reply, as in Telegram: a reply icon fades in at the right edge, and letting go past
 * `REPLY_AT` replies. A swipe to the right stays free for the iOS back gesture; a vertical drag scrolls the list.
 */
function SwipeToReply({ onReply, children }: { onReply: () => void; children: ReactNode }) {
  const { colors } = useTheme()
  const offset = useRef(new Animated.Value(0)).current
  const reply = useRef(onReply)
  reply.current = onReply
  const responder = useMemo(() => {
    const settle = () => Animated.spring(offset, { toValue: 0, useNativeDriver: true, bounciness: 0 }).start()
    return PanResponder.create({
      onMoveShouldSetPanResponder: (_, gesture) => gesture.dx < -12 && Math.abs(gesture.dx) > Math.abs(gesture.dy) * 2,
      onPanResponderTerminationRequest: () => false,
      onPanResponderMove: (_, gesture) => offset.setValue(Math.min(0, Math.max(-REPLY_AT * 1.4, gesture.dx))),
      onPanResponderRelease: (_, gesture) => {
        if (gesture.dx <= -REPLY_AT) reply.current()
        settle()
      },
      onPanResponderTerminate: settle,
    })
  }, [offset])
  return (
    <View {...responder.panHandlers}>
      <Animated.View
        pointerEvents="none"
        className="absolute right-3 top-0 bottom-0 justify-center"
        style={{ opacity: offset.interpolate({ inputRange: [-REPLY_AT, -16], outputRange: [1, 0], extrapolate: 'clamp' }) }}
      >
        <Icon name="reply" size={20} color={colors.mutedForeground} />
      </Animated.View>
      <Animated.View style={{ transform: [{ translateX: offset }] }}>{children}</Animated.View>
    </View>
  )
}

/** "2 replies · last reply 5m ago" with the last reply's preview, behind a 2px guide line. Opens the thread. */
function ReplySummary({ message, handlers }: { message: MessageRecord; handlers: MessageHandlers }) {
  const reply = message.last_reply
  const replies = `${message.reply_count} ${message.reply_count === 1 ? 'reply' : 'replies'}`
  const unread = handlers.threadUnread?.(message.id) ?? false
  return (
    <Pressable
      accessibilityRole="button"
      accessibilityLabel={`Open thread, ${replies}${unread ? ', unread replies' : ''}`}
      onPress={() => handlers.onOpenThread?.(message)}
      className="mt-1.5 -ml-1 py-1 pl-1 pr-2 rounded-md active:bg-muted"
    >
      <View className="border-l-2 border-border pl-2.5 gap-1">
        {reply ? (
          <View className="flex-row items-center gap-1.5 min-w-0">
            {reply.bot_kind === 'assistant' ? (
              <OrbitMark size={16} />
            ) : (
              <Avatar id={reply.bot_name ? `bot:${reply.bot_name}` : reply.author_id} name={reply.bot_name ?? handlers.nameOf(reply.author_id)} size={16} />
            )}
            <Text numberOfLines={1} className="font-noto-medium text-[12px] leading-[16px] shrink-0 text-foreground/90">
              {reply.bot_name ?? handlers.nameOf(reply.author_id)}
            </Text>
            <Text numberOfLines={1} className="text-[13px] leading-[17px] shrink text-muted-foreground">
              {mediaLabel(reply) ?? handlers.text(reply.body)}
            </Text>
          </View>
        ) : null}
        <View className="flex-row items-center gap-1.5">
          {unread ? <View className="size-1.5 bg-primary" /> : null}
          <Text className={`text-[12px] leading-[16px] ${unread ? 'font-noto-bold text-foreground' : 'font-noto-medium text-foreground/90'}`}>{replies}</Text>
          {message.last_reply_at ? <Text className={`text-[12px] leading-[16px] text-muted-foreground ${unread ? 'font-noto-semibold' : ''}`}>last reply {relativeAgo(message.last_reply_at)}</Text> : null}
        </View>
      </View>
    </Pressable>
  )
}

/** A workspace sticker: 120px, whole, animated when its image is. */
export function Sticker({ url, name }: { url: string; name: string }) {
  const image = useServerImage()
  return (
    <View className="mt-1">
      <ChatImage source={image(url)} label={`Sticker ${name}`} contain style={STICKER_SIZE} />
    </View>
  )
}

const STICKER_SIZE = { width: 120, height: 120 }
const GIF_MAX = 260

/**
 * A GIF or sticker from KLIPY, straight from its CDN. A GIF keeps its aspect ratio in at most 260×260 (less on a narrow
 * screen), rounded; a sticker sits like a workspace sticker.
 */
export function MessageMedia({ media }: { media: ChatMediaBody }) {
  const { width: screen } = useWindowDimensions()
  const label = `${media.kind === 'gif' ? 'GIF' : 'Sticker'}${media.title ? ` ${media.title}` : ''}`
  if (media.kind === 'sticker') {
    return (
      <View className="mt-1">
        <ChatImage source={{ uri: media.url }} label={label} contain style={STICKER_SIZE} />
      </View>
    )
  }
  // the row's padding, avatar column and gap, as `Attachments` counts them
  const size = fitSize(media.width, media.height, Math.min(screen - 12 - 30 - 8 - 12, GIF_MAX), GIF_MAX)
  return (
    <View className="mt-1 rounded-md overflow-hidden bg-muted" style={size}>
      <ChatImage source={{ uri: media.url }} label={label} style={size} />
    </View>
  )
}

/** The web `Attachments` at phone size: images in a grid (one alone up to 300px high), other files as cards. */
export function Attachments({ files, hasText }: { files: readonly ChatFileRecord[]; hasText: boolean }) {
  const image = useServerImage()
  const { width: screen } = useWindowDimensions()
  const [viewing, setViewing] = useState<ChatFileRecord | null>(null)
  const images = files.filter((file) => isImage(file) && !file.deleted)
  const others = files.filter((file) => !isImage(file) || file.deleted)
  const maxWidth = Math.min(screen - 12 - 30 - 8 - 12, 512)
  const single = images.length === 1 ? images[0] : undefined
  const singleSize = single?.width && single.height ? fitSize(single.width, single.height, maxWidth, 300) : { width: maxWidth, height: 200 }
  const columns = images.length === 3 ? 3 : 2
  const cell = (maxWidth - (columns - 1) * 4) / columns

  return (
    <View className={`gap-2 ${hasText ? 'mt-2' : 'mt-1'}`}>
      {images.length > 0 ? (
        <View className="flex-row flex-wrap gap-1" style={{ maxWidth }}>
          {images.slice(0, 4).map((file, index) => (
            <Pressable key={file.id} accessibilityRole="imagebutton" accessibilityLabel={`Open image ${file.file_name}`} onPress={() => setViewing(file)}>
              <Image
                source={image(file.url)}
                className="rounded-md bg-muted" style={single ? singleSize : { width: cell, height: cell }}
                resizeMode={single ? 'contain' : 'cover'}
              />
              {index === 3 && images.length > 4 ? (
                <View className="absolute inset-0 rounded-md items-center justify-center bg-black/60">
                  <Text className="font-noto-semibold text-[18px] text-white">+{images.length - 4}</Text>
                </View>
              ) : null}
            </Pressable>
          ))}
        </View>
      ) : null}
      {others.map((file) => (
        <FileCard key={file.id} file={file} />
      ))}
      <ImageViewer file={viewing} onClose={() => setViewing(null)} />
    </View>
  )
}

/**
 * Downloads a chat file with the session's token into the cache and hands it to the system preview (Quick Look on
 * iOS, the app for its type on Android), where it can be saved or shared.
 */
export function useOpenFile() {
  const { session } = useOrbit()
  const image = useServerImage()
  const [opening, setOpening] = useState<string | null>(null)
  const open = async (file: ChatFileRecord) => {
    if (Platform.OS === 'web') return void window.open(image(file.url).uri, '_blank')
    setOpening(file.id)
    try {
      const target = new File(Paths.cache, `chat-${file.id}-${file.file_name.replace(/[/\\]/g, '_')}`)
      const local = target.exists ? target : await File.downloadFileAsync(image(file.url).uri, target, { headers: sessionHeaders(session), idempotent: true })
      if (await local.canPreview()) await local.preview()
      else await Share.share({ url: local.uri, title: file.file_name })
    } catch (error) {
      showError(`Could not open ${file.file_name}`, error)
    } finally {
      setOpening(null)
    }
  }
  return { open, opening }
}

function FileCard({ file }: { file: ChatFileRecord }) {
  const { colors } = useTheme()
  const { open, opening } = useOpenFile()
  if (file.deleted) {
    return (
      <View accessibilityLabel={`Deleted file ${file.file_name}`} className="max-w-112 flex-row items-center gap-3 p-3 rounded-lg border border-dashed border-border">
        <Icon name="attach" size={28} color={colors.mutedForeground} />
        <View className="flex-1 min-w-0">
          <Text className="font-noto-medium text-[14px] leading-[20px] text-muted-foreground">Deleted file</Text>
          <Text numberOfLines={1} className="text-[12px] leading-[16px] text-muted-foreground">{file.file_name} · an admin deleted it</Text>
        </View>
      </View>
    )
  }
  return (
    <Pressable
      accessibilityRole="button"
      accessibilityLabel={`Open ${file.file_name}, ${fileSize(file.size_bytes)}`}
      onPress={() => void open(file)}
      className="max-w-112 flex-row items-center gap-3 p-3 rounded-lg border border-border bg-background active:bg-muted"
    >
      <Icon name="attach" size={28} color={colors.mutedForeground} />
      <View className="flex-1 min-w-0">
        <Text numberOfLines={1} className="font-noto-medium text-[14px] leading-[20px]">
          {file.file_name}
        </Text>
        <Text className="text-[12px] leading-[16px] text-muted-foreground">{fileSize(file.size_bytes)}</Text>
      </View>
      {opening === file.id ? <Spinner /> : <Icon name="download" size={20} color={colors.mutedForeground} />}
    </Pressable>
  )
}

/** An image of a message over the whole screen, with its name, Close and Open (save or share). */
export function ImageViewer({ file, onClose }: { file: ChatFileRecord | null; onClose: () => void }) {
  const image = useServerImage()
  const { open, opening } = useOpenFile()
  // Read outside the Modal: a SafeAreaView inside a full-screen iOS Modal measures no insets, and the bar sat under the status bar.
  const insets = useSafeAreaInsets()
  return (
    <Modal visible={file !== null} animationType="fade" onRequestClose={onClose}>
      <View className="flex-1 bg-black" style={{ paddingTop: insets.top, paddingBottom: insets.bottom, paddingLeft: insets.left, paddingRight: insets.right }}>
        <View className="h-12 flex-row items-center gap-2 px-2">
          <IconButton icon="x" label="Close" size={36} iconSize={22} color={cssColors.white} onPress={onClose} />
          <Text numberOfLines={1} className="font-noto-medium text-[14px] flex-1 text-white">
            {file?.file_name}
          </Text>
          {file ? opening ? <Spinner color={cssColors.white} /> : <IconButton icon="download" label="Open or save" size={36} iconSize={22} color={cssColors.white} onPress={() => void open(file)} /> : null}
        </View>
        {file ? <Image accessibilityLabel={file.file_name} source={image(file.url)} className="flex-1" resizeMode="contain" /> : null}
      </View>
    </Modal>
  )
}
