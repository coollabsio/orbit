import { fileRefusal, fileSize, isImage, type OutgoingFile } from '@orbit/assistant'
import * as DocumentPicker from 'expo-document-picker'
import type { PasteEventPayload } from 'expo-paste-input'
import * as ImagePicker from 'expo-image-picker'
import { useRef, useState } from 'react'
import { Image, Platform, Pressable, ScrollView, View } from 'react-native'

import type { AssistantFile } from '../../data/assistant-api'
import { showError } from '../../hooks/chat'
import { useTheme } from '../../theme'
import { Icon, IconButton, Spinner, Text } from '../../ui'
import { TextInput } from '../../ui/scaled'
import { uploadPart } from '../../upload-part'
import { ActionSheet } from '../chat/Sheet'
import { PasteField } from '../PasteField'

type Picked = { uri: string; name: string; mimeType: string; size?: number }

type Attachment = Picked & {
  key: string
  status: 'uploading' | 'ready' | 'failed'
  stored?: AssistantFile
  error?: string
}

const extension = (mimeType: string) => mimeType.split('/')[1]?.replace('jpeg', 'jpg') ?? 'png'

/** The composer's files: each uploads as soon as it is picked; a refused or failed one says why until removed. */
function useAttachments(upload: ((part: Blob) => Promise<AssistantFile>) | undefined) {
  const [items, setItems] = useState<Attachment[]>([])
  const live = useRef(items)
  live.current = items
  const patch = (key: string, change: Partial<Attachment>) => setItems((list) => list.map((item) => (item.key === key ? { ...item, ...change } : item)))
  return {
    items,
    add(picked: Picked[]) {
      if (!upload || picked.length === 0) return
      let count = live.current.filter((item) => item.status !== 'failed').length
      const added = picked.map((file): Attachment => {
        const refusal = fileRefusal({ name: file.name, type: file.mimeType }, count)
        if (!refusal) count++
        return { ...file, key: `${Date.now()}-${Math.random()}`, status: refusal ? 'failed' : 'uploading', error: refusal ?? undefined }
      })
      setItems((list) => [...list, ...added])
      for (const item of added) {
        if (item.status !== 'uploading') continue
        uploadPart(item.uri, item.name)
          .then(upload)
          .then(
            (stored) => patch(item.key, { status: 'ready', stored, size: stored.size }),
            (error: unknown) => patch(item.key, { status: 'failed', error: error instanceof Error && error.message ? error.message : 'Upload failed.' }),
          )
      }
    },
    remove: (key: string) => setItems((list) => list.filter((item) => item.key !== key)),
    clear: () => setItems([]),
  }
}

function AttachmentChip({ item, onRemove }: { item: Attachment; onRemove: () => void }) {
  const { colors } = useTheme()
  const line = item.status === 'failed' ? item.error : item.status === 'uploading' ? 'Uploading…' : item.size !== undefined ? fileSize(item.size) : 'Ready'
  return (
    <View
      accessibilityLabel={item.name}
      className={`min-h-12 flex-row items-center gap-2 rounded-lg border bg-background py-1 pr-7 pl-1 ${item.status === 'failed' ? 'w-64 border-destructive/50' : 'max-w-48 border-border'}`}
    >
      <View className="size-10 items-center justify-center overflow-hidden rounded-md bg-muted">
        {isImage(item.mimeType) && item.status !== 'failed' ? <Image source={{ uri: item.uri }} className="size-10" /> : <Icon name="docText" size={18} color={colors.mutedForeground} />}
        {item.status === 'uploading' ? (
          <View className="absolute inset-0 items-center justify-center bg-background/60">
            <Spinner />
          </View>
        ) : null}
      </View>
      <View className="min-w-0 shrink">
        <Text numberOfLines={1} className="font-noto-medium text-[12px]">{item.name}</Text>
        <Text numberOfLines={item.status === 'failed' ? 3 : 1} accessibilityRole={item.status === 'failed' ? 'alert' : undefined} className={`text-[11px] ${item.status === 'failed' ? 'text-destructive' : 'text-muted-foreground'}`}>
          {line}
        </Text>
      </View>
      <View className="absolute top-0.5 right-0.5">
        <IconButton icon="x" label={`Remove ${item.name}`} size={22} iconSize={12} color={colors.mutedForeground} onPress={onRemove} />
      </View>
    </View>
  )
}

/**
 * The message box. While a run works, Stop ends it; while the run waits on an approval or an answer, the box says so
 * and stays closed. It never fades: it is where the person returns. With `upload`, photos and files come in by the
 * paperclip or a paste, and go out with the message.
 */
export function Composer({
  onSend,
  onStop,
  upload,
  busy,
  waitingFor,
  autoFocus = false,
}: {
  onSend: (text: string, files: OutgoingFile[]) => void
  onStop?: () => void
  upload?: (part: Blob) => Promise<AssistantFile>
  busy: boolean
  waitingFor?: 'approval' | 'input' | null
  autoFocus?: boolean
}) {
  const { colors, scheme } = useTheme()
  const [text, setText] = useState('')
  const [attachOpen, setAttachOpen] = useState(false)
  const attachments = useAttachments(upload)
  const items = attachments.items
  const blocked = busy || !!waitingFor
  const canSend = !blocked && items.every((item) => item.status === 'ready') && (!!text.trim() || items.length > 0)
  const send = () => {
    if (!canSend) return
    const files = items.flatMap((item): OutgoingFile[] => (item.stored ? [{ type: 'file', mediaType: item.stored.media_type, filename: item.stored.name, url: item.stored.url }] : []))
    onSend(text.trim(), files)
    setText('')
    attachments.clear()
  }
  // a pasted screenshot (the edit menu's Paste, or the keyboard's "Paste from Screenshots") becomes an attachment
  const onPaste = (payload: PasteEventPayload) => {
    if (payload.type !== 'images' || waitingFor) return
    attachments.add(payload.uris.map((uri, index) => {
      const ext = uri.split('.').pop()?.toLowerCase() ?? 'png'
      return { uri, name: `pasted-${Date.now()}-${index + 1}.${ext}`, mimeType: ext === 'jpg' || ext === 'jpeg' ? 'image/jpeg' : `image/${ext}` }
    }))
  }
  const pickImages = async (camera: boolean) => {
    // JPEG, so HEIC photos upload as images the model reads
    const options: ImagePicker.ImagePickerOptions = { mediaTypes: ['images'], allowsMultipleSelection: !camera, selectionLimit: 5, quality: 0.85 }
    if (camera) {
      const permission = await ImagePicker.requestCameraPermissionsAsync()
      if (!permission.granted) return showError('No camera access', new Error('Allow Orbit to use the camera in Settings.'))
    }
    const result = camera ? await ImagePicker.launchCameraAsync(options) : await ImagePicker.launchImageLibraryAsync(options)
    if (result.canceled) return
    attachments.add(result.assets.map((asset) => {
      const mimeType = asset.mimeType ?? 'image/jpeg'
      return { uri: asset.uri, name: asset.fileName ?? `photo-${Date.now()}.${extension(mimeType)}`, mimeType, size: asset.fileSize }
    }))
  }
  const pickDocuments = async () => {
    const result = await DocumentPicker.getDocumentAsync({ multiple: true, copyToCacheDirectory: true })
    if (result.canceled) return
    attachments.add(result.assets.map((asset) => ({ uri: asset.uri, name: asset.name, mimeType: asset.mimeType ?? '', size: asset.size })))
  }
  const placeholder = waitingFor === 'approval' ? 'Approve or deny above to go on' : waitingFor === 'input' ? 'Answer above to go on' : 'Ask about tasks, docs or mail'
  const stop = (busy || waitingFor) && onStop
  const field = (
    <TextInput
      accessibilityLabel="Message the assistant"
      autoFocus={autoFocus}
      multiline
      value={text}
      editable={!waitingFor}
      onChangeText={setText}
      placeholder={placeholder}
      placeholderTextColor={colors.mutedForeground}
      selectionColor={colors.primary}
      keyboardAppearance={scheme}
      className="max-h-40 min-h-9 flex-1 py-1.5 font-noto text-[16px] leading-[24px] text-foreground"
    />
  )
  return (
    <View className="gap-1.5 rounded-xl border border-border bg-card p-1.5">
      {items.length > 0 ? (
        <ScrollView horizontal keyboardShouldPersistTaps="handled" contentContainerClassName="gap-1.5" accessibilityLabel="Attached files">
          {items.map((item) => (
            <AttachmentChip key={item.key} item={item} onRemove={() => attachments.remove(item.key)} />
          ))}
        </ScrollView>
      ) : null}
      <View className={`flex-row items-end gap-1 ${upload ? '' : 'pl-1.5'}`}>
        {upload ? (
          <View className="h-9 justify-center">
            <IconButton icon="attach" label="Attach files" size={32} iconSize={18} color={colors.mutedForeground} disabled={!!waitingFor} onPress={() => setAttachOpen(true)} />
          </View>
        ) : null}
        {upload ? <PasteField onPaste={onPaste}>{field}</PasteField> : field}
        <Pressable
          accessibilityRole="button"
          accessibilityLabel={stop ? 'Stop' : 'Send'}
          accessibilityState={{ disabled: stop ? false : !canSend }}
          disabled={stop ? false : !canSend}
          onPress={stop ? onStop : send}
          hitSlop={4}
          // a press answers at once: the button gives under the finger, as the web's scale(0.97)
          className={`size-9 items-center justify-center rounded-lg active:scale-95 ${stop ? 'bg-secondary' : 'bg-primary'} ${stop || canSend ? 'opacity-100' : 'opacity-50'}`}
        >
          <Icon name={stop ? 'square' : 'arrowUp'} size={18} color={stop ? colors.secondaryForeground : colors.primaryForeground} />
        </Pressable>
      </View>
      {upload ? (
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
      ) : null}
    </View>
  )
}
