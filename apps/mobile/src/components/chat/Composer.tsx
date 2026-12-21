import { useQueryClient } from '@tanstack/react-query'
import { applyChatActions, applyChatEvents, chatQueryKeys } from '../../chat-cache'
import * as DocumentPicker from 'expo-document-picker'
import type { PasteEventPayload } from 'expo-paste-input'
import * as ImagePicker from 'expo-image-picker'
import { useEffect, useMemo, useRef, useState } from 'react'
import { Image, Platform, Pressable, ScrollView, Text as RNText, type TextInputInstance, View } from 'react-native'
import { TextInput } from '../../ui/scaled'

import { decodeMentions, klipyMedia, newNonce, type ThreadPages, upsertThreadMessage } from '../../data/chat'
import * as chat from '../../data/chat-api'
import type { CustomStickerRecord } from '../../data/custom-emoji-api'
import { ownTyping } from '../../data/chat-typing'
import { encodeMentions, GLOBAL_MENTIONS, mentionSegments, ORBIT_MENTION, type MentionTarget } from '../../data/mentions'
import { useAssistantReady } from '../../hooks/assistant'
import type { MessageRecord } from '../../data/orbit'
import { showError, useKlipyEnabled } from '../../hooks/chat'
import { useCustomStickers } from '../../hooks/custom-emoji'
import { useConversations, useMentionPeople, usePeople } from '../../queries'
import { MentionSuggestions, useMentionField } from '../MentionSuggestions'

import { useOrbit } from '../../orbit-context'
import { useTheme } from '../../theme'
import { Icon, IconButton, Spinner, Text } from '../../ui'
import { uploadPart } from '../../upload-part'
import { EmojiPicker } from './EmojiPicker'
import { StickerPicker } from './StickerPicker'
import { ActionSheet } from './Sheet'
import { PasteField } from '../PasteField'

/** A picked file: it uploads at once, and the message names it once it is there. */
interface DraftFile {
  key: string
  name: string
  /** Local preview of an image. */
  previewUri: string | null
  status: 'uploading' | 'ready' | 'failed'
  file: chat.ChatFileRecord | null
}

/** A message the server has not confirmed yet. */
export interface PendingMessage {
  nonce: string
  body: string
  files: number
  /** A workspace sticker sent alone. */
  sticker?: { url: string; name: string }
  /** A GIF or sticker from KLIPY sent alone. */
  media?: chat.ChatMediaBody
}

/** What the sticker picker hands the composer: a workspace sticker, or a GIF or sticker from KLIPY. */
export type StickerPick = { kind: 'sticker'; sticker: CustomStickerRecord } | { kind: 'klipy'; item: chat.KlipyItem }

/** What the composer writes: a new message (maybe quoting one) or an edit of your own. */
type Mode = { kind: 'new'; replyTo: MessageRecord | null } | { kind: 'edit'; message: MessageRecord }

/**
 * The composer's state and its writes for one conversation or thread: the draft, the picked files and their uploads,
 * the reply or edit target, and the messages on their way.
 */
export function useComposer(conversationId: string, threadRootId: string | null) {
  const { client, workspaceId } = useOrbit()
  const queryClient = useQueryClient()
  const [draft, setDraft] = useState('')
  const [files, setFiles] = useState<DraftFile[]>([])
  const [mode, setMode] = useState<Mode>({ kind: 'new', replyTo: null })
  // Reply and Edit open the keyboard; `delay` lets a closing sheet slide away first.
  const [focusRequest, setFocusRequest] = useState({ id: 0, delay: 0 })
  const requestFocus = (delay: number) => setFocusRequest((request) => ({ id: request.id + 1, delay }))
  const [alsoInChannel, setAlsoInChannel] = useState(false)
  const [pending, setPending] = useState<PendingMessage[]>([])
  // The draft holds `@Name` and `#name`; the stored body `<@id>` and `<#id>`, as on the web.
  const people = usePeople()
  const mentionable = useMentionPeople()
  const conversations = useConversations().data
  const conversation = conversations?.find((item) => item.id === conversationId)
  const channels = useMemo<MentionTarget[]>(() => (conversations ?? []).filter((item) => item.kind !== 'dm').map(({ id, name }) => ({ id, name })), [conversations])
  // Who `@` offers: everybody in a public channel, the members of a private channel or a DM; `@channel` and `@here`
  // outside a thread.
  // `@Orbit` while the assistant is ready, except in the DM with Orbit, where every message asks it
  const assistantReady = useAssistantReady()
  const mentionPeople = useMemo(
    () => [
      ...(assistantReady && !conversation?.assistant ? [ORBIT_MENTION] : []),
      ...mentionable.filter((person) => conversation?.kind === 'public' || conversation?.member_ids.includes(person.id)),
      ...(threadRootId === null ? GLOBAL_MENTIONS : []),
    ],
    [mentionable, conversation, threadRootId, assistantReady],
  )

  const upload = (key: string, picked: { uri: string; name: string; width?: number; height?: number }) =>
    uploadPart(picked.uri, picked.name)
      .then((part) => chat.uploadFile(client, workspaceId, { part, width: picked.width, height: picked.height }))
      .then(
      (file) => setFiles((list) => list.map((item) => (item.key === key ? { ...item, status: 'ready', file } : item))),
      (error) => {
        setFiles((list) => list.map((item) => (item.key === key ? { ...item, status: 'failed' } : item)))
        showError('The file was not uploaded', error)
      },
    )

  const addFiles = (picked: { name: string; uri: string; image: boolean; width?: number; height?: number }[]) => {
    for (const item of picked) {
      const key = newNonce()
      setFiles((list) => [...list, { key, name: item.name, previewUri: item.image ? item.uri : null, status: 'uploading', file: null }])
      void upload(key, item)
    }
  }

  const received = (message: MessageRecord) => {
    applyChatActions(queryClient, workspaceId, [{ kind: 'upsert-message', conversationId, message }])
    if (message.thread_root_id) {
      queryClient.setQueryData<ThreadPages>(chatQueryKeys.thread(workspaceId, message.thread_root_id), (data) => data && upsertThreadMessage(data, message))
    }
  }

  const ready = files.filter((item) => item.status === 'ready')
  const uploading = files.some((item) => item.status === 'uploading')
  const canSend = !uploading && (draft.trim() !== '' || (mode.kind === 'new' && ready.length > 0))

  const send = () => {
    const typed = draft.trim()
    const body = encodeMentions(typed, people, channels)
    if (!canSend) return
    if (mode.kind === 'edit') {
      const { message } = mode
      setDraft('')
      setMode({ kind: 'new', replyTo: null })
      if (body === message.body) return
      chat.editMessage(client, workspaceId, message.id, body).then(
        ({ result, events }) => {
          applyChatEvents(queryClient, workspaceId, events)
          received(result)
        },
        (error) => {
          setDraft(typed)
          setMode({ kind: 'edit', message })
          showError('The message was not edited', error)
        },
      )
      return
    }
    const item = { nonce: newNonce(), body, files: ready.length }
    const replyTo = mode.replyTo
    // the typing signal ends with the message, so the next keystroke sends a new one
    ownTyping.sent(conversationId, threadRootId)
    const fileIds = ready.flatMap((file) => (file.file ? [file.file.id] : []))
    setDraft('')
    setFiles([])
    setMode({ kind: 'new', replyTo: null })
    deliver(item, { body, nonce: item.nonce, threadRootId, replyToId: replyTo?.id ?? null, fileIds, alsoInChannel: threadRootId !== null && alsoInChannel }, (error) => {
      setDraft((current) => current || typed)
      showError('Message not sent', error)
    })
  }

  /** Shows `item` until the server confirms the message, then puts the message into the caches. */
  const deliver = (item: PendingMessage, message: chat.OutgoingMessage, failed: (error: unknown) => void) => {
    setPending((list) => [...list, item])
    chat.send(client, workspaceId, conversationId, message).then(
      ({ result, events }) => {
        applyChatEvents(queryClient, workspaceId, events)
        received(result)
        setPending((list) => list.filter((other) => other.nonce !== item.nonce))
      },
      (error) => {
        setPending((list) => list.filter((other) => other.nonce !== item.nonce))
        failed(error)
      },
    )
  }

  /**
   * A picked sticker or GIF goes at once, with no text, quoting the reply target. The draft and its files stay for the
   * next message: the server takes a sticker or GIF only alone.
   */
  const sendPick = (pick: StickerPick) => {
    if (mode.kind !== 'new') return
    const replyTo = mode.replyTo
    const media = pick.kind === 'klipy' ? klipyMedia(pick.item) : null
    const item: PendingMessage = { nonce: newNonce(), body: '', files: 0, ...(pick.kind === 'sticker' ? { sticker: { url: pick.sticker.url, name: pick.sticker.name } } : { media: media ?? undefined }) }
    // every later reply, cancel, edit or send sets a new mode object: a failure restores the reply only while this one stays
    const cleared: Mode = { kind: 'new', replyTo: null }
    setMode(cleared)
    deliver(
      item,
      {
        body: '',
        nonce: item.nonce,
        threadRootId,
        replyToId: replyTo?.id ?? null,
        alsoInChannel: threadRootId !== null && alsoInChannel,
        stickerId: pick.kind === 'sticker' ? pick.sticker.id : null,
        media,
      },
      (error) => {
        if (replyTo) setMode((current) => (current === cleared ? { kind: 'new', replyTo } : current))
        showError(pick.kind === 'klipy' && pick.item.kind === 'gif' ? 'GIF not sent' : 'Sticker not sent', error)
      },
    )
  }

  return {
    draft,
    setDraft,
    files,
    removeFile: (key: string) => setFiles((list) => list.filter((item) => item.key !== key)),
    addFiles,
    /** The member changed the text: the others see them typing (not while they edit a sent message). */
    type: (next: string) => {
      setDraft(next)
      if (next.trim() !== '' && mode.kind !== 'edit') ownTyping.typed(conversationId, threadRootId)
    },
    mode,
    focusRequest,
    reply: (message: MessageRecord, focusDelay = 0) => {
      setMode({ kind: 'new', replyTo: message })
      requestFocus(focusDelay)
    },
    edit: (message: MessageRecord, focusDelay = 0) => {
      setMode({ kind: 'edit', message })
      setDraft(decodeMentions(message.body, people, channels))
      requestFocus(focusDelay)
    },
    cancelMode: () => {
      if (mode.kind === 'edit') setDraft('')
      setMode({ kind: 'new', replyTo: null })
    },
    alsoInChannel,
    setAlsoInChannel,
    pending,
    canSend,
    send,
    sendPick,
    mentionPeople,
    channels,
  }
}

export type ComposerState = ReturnType<typeof useComposer>

/**
 * The web chat composer: the reply or edit banner, the picked files, the field, then attach / emoji / mention on the
 * left and send on the right. In a thread, "Also send to" the conversation sits under it.
 */
export function Composer({ state, placeholder, nameOf, alsoSendTo }: { state: ComposerState; placeholder: string; nameOf: (userId: string) => string; alsoSendTo?: string }) {
  const { colors, scheme } = useTheme()
  const [focused, setFocused] = useState(false)
  const [attachOpen, setAttachOpen] = useState(false)
  const [emojiOpen, setEmojiOpen] = useState(false)
  const [stickerOpen, setStickerOpen] = useState(false)
  // the GIFs and stickers button shows when there is something to pick: KLIPY is on, or the workspace has stickers
  const klipy = useKlipyEnabled()
  const stickers = useCustomStickers(true).data ?? []
  const { draft, setDraft, mode } = state
  const input = useRef<TextInputInstance>(null)
  const { focusRequest } = state
  useEffect(() => {
    if (focusRequest.id === 0) return
    const timer = setTimeout(() => input.current?.focus(), focusRequest.delay)
    return () => clearTimeout(timer)
  }, [focusRequest])
  const mention = useMentionField({ text: draft, setText: setDraft, people: state.mentionPeople, channels: state.channels, inputRef: input, tasks: true })
  // A pasted photo (the edit menu's Paste, or the keyboard's "Paste from Screenshots") becomes an attachment.
  const onPaste = (payload: PasteEventPayload) => {
    if (payload.type !== 'images' || mode.kind === 'edit') return
    state.addFiles(payload.uris.map((uri, index) => ({ name: `pasted-${Date.now()}-${index + 1}.${uri.split('.').pop() ?? 'png'}`, uri, image: true })))
  }

  const pickImages = async (camera: boolean) => {
    const options: ImagePicker.ImagePickerOptions = { mediaTypes: ['images', 'videos'], allowsMultipleSelection: !camera, selectionLimit: 10, quality: 0.9 }
    if (camera) {
      const permission = await ImagePicker.requestCameraPermissionsAsync()
      if (!permission.granted) return showError('No camera access', new Error('Allow Orbit to use the camera in Settings.'))
    }
    const result = camera ? await ImagePicker.launchCameraAsync(options) : await ImagePicker.launchImageLibraryAsync(options)
    if (result.canceled) return
    state.addFiles(
      result.assets.map((asset) => ({
        name: asset.fileName ?? `photo-${Date.now()}.${asset.mimeType?.split('/')[1] ?? 'jpg'}`,
        uri: asset.uri,
        image: asset.type === 'image',
        width: asset.width || undefined,
        height: asset.height || undefined,
      })),
    )
  }
  const pickDocuments = async () => {
    const result = await DocumentPicker.getDocumentAsync({ multiple: true, copyToCacheDirectory: true })
    if (result.canceled) return
    state.addFiles(
      result.assets.map((asset) => ({
        name: asset.name,
        uri: asset.uri,
        image: asset.mimeType?.startsWith('image/') ?? false,
      })),
    )
  }

  const banner = mode.kind === 'edit' ? 'Editing message' : mode.replyTo ? `Replying to ${nameOf(mode.replyTo.author_id)}` : null
  return (
    <View className="m-2 gap-1.5">
      {banner ? (
        <View className="flex-row items-center gap-1.5 pl-2.5">
          <Icon name={mode.kind === 'edit' ? 'edit' : 'reply'} size={14} color={colors.mutedForeground} />
          <Text numberOfLines={1} className="text-[12px] flex-1 text-muted-foreground">
            {banner}
          </Text>
          <IconButton icon="x" label={mode.kind === 'edit' ? 'Cancel editing' : 'Cancel reply'} size={24} iconSize={14} color={colors.mutedForeground} onPress={state.cancelMode} />
        </View>
      ) : null}
      <View className={`rounded-lg border bg-input/30 ${focused ? 'border-ring' : 'border-input'}`}>
        {state.files.length > 0 ? (
          <ScrollView horizontal keyboardShouldPersistTaps="handled" contentContainerClassName="gap-1.5 p-2 pb-0">
            {state.files.map((file) => (
              <View key={file.key} className={`h-14 flex-row items-center gap-2 pr-7 rounded-md border bg-background overflow-hidden ${file.previewUri ? 'pl-0' : 'pl-2.5'} ${file.status === 'failed' ? 'border-destructive' : 'border-border'}`}>
                {file.previewUri ? <Image source={{ uri: file.previewUri }} className="size-14" /> : <Icon name="attach" size={18} color={colors.mutedForeground} />}
                <View className="max-w-35">
                  <Text numberOfLines={1} className="font-noto-medium text-[12px]">
                    {file.name}
                  </Text>
                  <Text className={`text-[11px] ${file.status === 'failed' ? 'text-destructive' : 'text-muted-foreground'}`}>{file.status === 'uploading' ? 'Uploading…' : file.status === 'failed' ? 'Upload failed' : 'Ready'}</Text>
                </View>
                {file.status === 'uploading' ? <Spinner /> : null}
                <View className="absolute top-0.5 right-0.5">
                  <IconButton icon="x" label={`Remove ${file.name}`} size={22} iconSize={12} color={colors.mutedForeground} onPress={() => state.removeFile(file.key)} />
                </View>
              </View>
            ))}
          </ScrollView>
        ) : null}
        <MentionSuggestions suggestions={mention.suggestions} onPick={mention.pick} loading={mention.searchingTasks} />
        <PasteField onPaste={onPaste}>
          <TextInput
            {...mention.inputProps}
            onChangeText={state.type}
            onFocus={() => setFocused(true)}
            onBlur={() => setFocused(false)}
            placeholder={placeholder}
            placeholderTextColor={colors.mutedForeground}
            selectionColor={colors.primary}
            keyboardAppearance={scheme}
            multiline
            numberOfLines={1}
            accessibilityLabel={placeholder}
            className="min-h-10 max-h-40 px-3 py-2 text-[16px] leading-[24px] font-noto text-foreground"
          >
            {/* the text as children, so a mention shows as one, as in the web's box: Orbit's in its own weight */}
            {mentionSegments(draft, state.mentionPeople, state.channels).map((segment, i) =>
              segment.mention ? (
                <RNText key={i} className={`bg-primary/10 text-primary ${segment.mention === 'orbit' ? 'font-noto-semibold' : ''}`}>
                  {segment.text}
                </RNText>
              ) : (
                segment.text
              ),
            )}
          </TextInput>
        </PasteField>
        <View className="flex-row items-center gap-1 p-1.5">
          <IconButton icon="attach" label="Attach files" size={32} iconSize={20} disabled={mode.kind === 'edit'} onPress={() => setAttachOpen(true)} />
          <IconButton icon="smile" label="Emoji" size={32} iconSize={20} onPress={() => setEmojiOpen(true)} />
          {klipy || stickers.length > 0 ? (
            <IconButton icon="sticker" label={klipy ? 'GIFs and stickers' : 'Stickers'} size={32} iconSize={20} disabled={mode.kind === 'edit'} onPress={() => setStickerOpen(true)} />
          ) : null}
          <IconButton icon="at" label="Mention" size={32} iconSize={20} onPress={() => mention.mention('@')} />
          <IconButton icon="hashtag" label="Mention a channel or task" size={32} iconSize={20} onPress={() => mention.mention('#')} />
          <View className="flex-1" />
          <Pressable
            accessibilityRole="button"
            accessibilityLabel={mode.kind === 'edit' ? 'Save' : 'Send'}
            accessibilityState={{ disabled: !state.canSend }}
            disabled={!state.canSend}
            onPress={state.send}
            hitSlop={4}
            className={`size-8 rounded-lg items-center justify-center active:bg-muted ${state.canSend ? 'opacity-100' : 'opacity-50'}`}
          >
            <Icon name={mode.kind === 'edit' ? 'check' : 'send'} size={20} color={colors.foreground} />
          </Pressable>
        </View>
      </View>
      {alsoSendTo !== undefined ? (
        <Pressable
          accessibilityRole="checkbox"
          accessibilityState={{ checked: state.alsoInChannel }}
          onPress={() => state.setAlsoInChannel(!state.alsoInChannel)}
          className="flex-row items-center gap-2 px-1 py-0.5"
        >
          <View className={`size-4 rounded-[4px] border items-center justify-center ${state.alsoInChannel ? 'border-primary bg-primary' : 'border-input'}`}>
            {state.alsoInChannel ? <Icon name="check" size={11} color={colors.primaryForeground} /> : null}
          </View>
          <Text className="text-[12px] text-muted-foreground">Also send to {alsoSendTo}</Text>
        </Pressable>
      ) : null}
      <ActionSheet
        visible={attachOpen}
        title="Attach"
        items={[
          { key: 'library', label: 'Photo library', icon: 'display', onPress: () => void pickImages(false).catch((error) => showError('Could not open the photo library', error)) },
          ...(Platform.OS === 'web' ? [] : [{ key: 'camera', label: 'Take a photo', icon: 'display' as const, onPress: () => void pickImages(true).catch((error) => showError('Could not open the camera', error)) }]),
          { key: 'file', label: 'Choose a file', icon: 'documentDownload', onPress: () => void pickDocuments().catch((error) => showError('Could not open the files', error)) },
        ]}
        onClose={() => setAttachOpen(false)}
      />
      <EmojiPicker visible={emojiOpen} onPick={(emoji) => state.type(`${draft}${emoji}`)} onClose={() => setEmojiOpen(false)} />
      <StickerPicker visible={stickerOpen} klipy={klipy} stickers={stickers} onPick={state.sendPick} onClose={() => setStickerOpen(false)} />
    </View>
  )
}
