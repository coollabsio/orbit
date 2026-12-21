import { useEffect, useLayoutEffect, useRef, useState, type ClipboardEvent, type DragEvent } from 'react'
import type { FileUIPart } from 'ai'
import { ArrowUp, DocumentText, Paperclip2, Stop, Xmark } from 'reicon-react'
import { acceptedFileTypes, fileRefusal, fileSize, isImage } from '@orbit/assistant'
import type { AssistantFile } from '@orbit/api/generated/types.gen'
import { cn } from 'cn'
import { Button } from '@/components/ui/button'
import { Spinner } from '@/components/ui/spinner'
import { Tip } from '@/components/common/Tip'

const maxHeight = 200

type Attachment = {
  key: string
  file: File
  /** An object URL of an image, for its thumbnail. */
  preview: string | null
  status: 'uploading' | 'ready' | 'failed'
  stored?: AssistantFile
  error?: string
}

const hasFiles = (types: readonly string[] | DOMStringList | undefined) => !!types && Array.from(types as ArrayLike<string>).includes('Files')

/** The composer's files: each uploads as soon as it is added; a refused or failed one says why until removed. */
function useAttachments(upload: ((file: File) => Promise<AssistantFile>) | undefined) {
  const [items, setItems] = useState<Attachment[]>([])
  const live = useRef(items)
  live.current = items
  // leaving the composer frees the thumbnails
  useEffect(() => () => live.current.forEach((item) => item.preview && URL.revokeObjectURL(item.preview)), [])
  const patch = (key: string, change: Partial<Attachment>) => setItems((current) => current.map((item) => (item.key === key ? { ...item, ...change } : item)))
  return {
    items,
    add(files: Iterable<File>) {
      if (!upload) return
      let count = live.current.filter((item) => item.status !== 'failed').length
      const added: Attachment[] = []
      for (const file of files) {
        const refusal = fileRefusal(file, count)
        const item: Attachment = {
          key: crypto.randomUUID(),
          file,
          preview: !refusal && isImage(file.type) ? URL.createObjectURL(file) : null,
          status: refusal ? 'failed' : 'uploading',
          error: refusal ?? undefined,
        }
        added.push(item)
        if (!refusal) count++
      }
      if (added.length === 0) return
      setItems((current) => [...current, ...added])
      for (const item of added) {
        if (item.status !== 'uploading') continue
        upload(item.file).then(
          (stored) => patch(item.key, { status: 'ready', stored }),
          (error: unknown) => patch(item.key, { status: 'failed', error: error instanceof Error && error.message ? error.message : 'Upload failed.' }),
        )
      }
    },
    remove(key: string) {
      const item = live.current.find((candidate) => candidate.key === key)
      if (item?.preview) URL.revokeObjectURL(item.preview)
      setItems((current) => current.filter((candidate) => candidate.key !== key))
    },
    clear() {
      live.current.forEach((item) => item.preview && URL.revokeObjectURL(item.preview))
      setItems([])
    },
  }
}

function AttachmentChip({ item, onRemove }: { item: Attachment; onRemove: () => void }) {
  const name = item.file.name || 'Pasted file'
  const line = item.status === 'failed' ? item.error : item.status === 'uploading' ? 'Uploading…' : fileSize(item.file.size)
  return (
    <li
      aria-label={name}
      data-status={item.status}
      className="group relative flex min-h-11 max-w-44 items-center gap-2 rounded-lg border border-border bg-background py-1 pr-6 pl-1 data-[status=failed]:w-full data-[status=failed]:max-w-full data-[status=failed]:border-destructive/50"
    >
      <span className="relative flex size-9 shrink-0 items-center justify-center overflow-hidden rounded-md bg-muted text-muted-foreground">
        {item.preview ? <img src={item.preview} alt="" className="size-full object-cover" /> : <DocumentText aria-hidden className="size-4" />}
        {item.status === 'uploading' ? (
          <span className="absolute inset-0 flex items-center justify-center bg-background/60">
            <Spinner className="size-3.5" />
          </span>
        ) : null}
      </span>
      <span className="min-w-0 text-xs leading-tight">
        <span className="block truncate font-medium">{name}</span>
        <span role={item.status === 'failed' ? 'alert' : undefined} className={cn('block', item.status === 'failed' ? 'text-destructive' : 'truncate text-muted-foreground')} title={line}>
          {line}
        </span>
      </span>
      <button
        type="button"
        aria-label={`Remove ${name}`}
        className="absolute top-1 right-1 flex size-4 items-center justify-center rounded-sm text-muted-foreground outline-none hover:bg-muted hover:text-foreground focus-visible:bg-muted"
        onClick={onRemove}
      >
        <Xmark className="size-3" />
      </button>
    </li>
  )
}

/**
 * The message box. Enter sends, Shift+Enter starts a new line. While a run works, Stop ends it; while the run waits
 * on an approval or an answer, the box says so and stays closed. It never fades: it is where the person returns.
 * With `upload`, files come in by the paperclip, a paste or a drop, and go out with the message.
 */
export function Composer({
  onSend,
  onStop,
  upload,
  busy,
  waitingFor,
  autoFocus = true,
}: {
  onSend: (text: string, files: FileUIPart[]) => void
  onStop?: () => void
  upload?: (file: File) => Promise<AssistantFile>
  busy: boolean
  waitingFor?: 'approval' | 'input' | null
  autoFocus?: boolean
}) {
  const [text, setText] = useState('')
  const [dragging, setDragging] = useState(false)
  const attachments = useAttachments(upload)
  const box = useRef<HTMLTextAreaElement>(null)
  const picker = useRef<HTMLInputElement>(null)
  useLayoutEffect(() => {
    const el = box.current
    if (!el) return
    el.style.height = 'auto'
    el.style.height = `${Math.min(el.scrollHeight, maxHeight)}px`
  }, [text])
  const blocked = busy || !!waitingFor
  const items = attachments.items
  const filesReady = items.every((item) => item.status === 'ready')
  const canSend = !blocked && filesReady && (!!text.trim() || items.length > 0)
  const send = () => {
    if (!canSend) return
    const files = items.flatMap((item): FileUIPart[] =>
      item.stored ? [{ type: 'file', mediaType: item.stored.media_type, filename: item.stored.name, url: item.stored.url }] : [],
    )
    onSend(text.trim(), files)
    setText('')
    attachments.clear()
  }
  const onPaste = (event: ClipboardEvent<HTMLTextAreaElement>) => {
    const files = Array.from(event.clipboardData?.files ?? [])
    if (!upload || files.length === 0) return
    event.preventDefault()
    attachments.add(files)
  }
  const dragProps = upload
    ? {
        onDragOver: (event: DragEvent) => {
          if (!hasFiles(event.dataTransfer?.types)) return
          event.preventDefault()
          setDragging(true)
        },
        onDragLeave: (event: DragEvent) => {
          if (!event.currentTarget.contains(event.relatedTarget as Node | null)) setDragging(false)
        },
        onDrop: (event: DragEvent) => {
          setDragging(false)
          const files = Array.from(event.dataTransfer?.files ?? [])
          if (files.length === 0 || waitingFor) return
          event.preventDefault()
          attachments.add(files)
        },
      }
    : {}
  const placeholder = waitingFor === 'approval' ? 'Approve or deny above to go on' : waitingFor === 'input' ? 'Answer above to go on' : 'Ask about tasks, docs or mail'
  return (
    <form
      aria-label="Message"
      data-dragging={dragging || undefined}
      className="flex flex-col gap-1.5 rounded-xl border border-border bg-card p-1.5 focus-within:border-ring data-[dragging]:border-primary data-[dragging]:bg-primary/5"
      onSubmit={(event) => {
        event.preventDefault()
        send()
      }}
      {...dragProps}
    >
      {items.length > 0 ? (
        <ul aria-label="Attached files" className="flex flex-wrap gap-1.5">
          {items.map((item) => (
            <AttachmentChip key={item.key} item={item} onRemove={() => attachments.remove(item.key)} />
          ))}
        </ul>
      ) : null}
      <div className="flex items-end gap-1">
        {upload ? (
          <>
            <input
              ref={picker}
              type="file"
              multiple
              hidden
              aria-label="Attach files"
              accept={acceptedFileTypes}
              onChange={(event) => {
                attachments.add(Array.from(event.target.files ?? []))
                event.target.value = ''
              }}
            />
            <Tip label="Attach files">
              <Button
                type="button"
                size="icon"
                variant="ghost"
                aria-label="Attach"
                disabled={!!waitingFor}
                className="assistant-press shrink-0 rounded-lg text-muted-foreground"
                onClick={() => picker.current?.click()}
              >
                <Paperclip2 className="size-4" />
              </Button>
            </Tip>
          </>
        ) : null}
        <textarea
          ref={box}
          aria-label="Message the assistant"
          autoFocus={autoFocus}
          rows={1}
          value={text}
          disabled={!!waitingFor}
          placeholder={placeholder}
          className={cn('min-h-8 flex-1 resize-none bg-transparent py-1.5 text-sm outline-none placeholder:text-muted-foreground disabled:cursor-not-allowed', !upload && 'pl-1.5')}
          onChange={(event) => setText(event.target.value)}
          onPaste={onPaste}
          onKeyDown={(event) => {
            if (event.key === 'Enter' && !event.shiftKey && !event.nativeEvent.isComposing) {
              event.preventDefault()
              send()
            }
          }}
        />
        {(busy || waitingFor) && onStop ? (
          <Button type="button" size="icon" variant="secondary" aria-label="Stop" className="assistant-press shrink-0 rounded-lg" onClick={onStop}>
            <Stop className="size-4" />
          </Button>
        ) : (
          <Button type="submit" size="icon" aria-label="Send" disabled={!canSend} className="assistant-press shrink-0 rounded-lg">
            <ArrowUp className="size-4" />
          </Button>
        )}
      </div>
    </form>
  )
}
