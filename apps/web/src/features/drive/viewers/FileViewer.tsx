import { lazy, Suspense, useRef, useState, type ComponentProps, type KeyboardEvent, type ReactNode } from 'react'
import { cn } from 'cn'
import { ArrowLeft2, ArrowRight2, Download, Export, InfoCircle, Xmark as Close } from 'reicon-react'
import type { DriveItem } from '@orbit/api/generated/types.gen'
import { Button, buttonVariants } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Spinner } from '@/components/ui/spinner'
import { Tip } from '@/components/common/Tip'
import { VIEWER_CONTROL } from '@/components/common/viewerControl'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { DetailsPanel } from '../components/DetailsPanel'
import { downloadUrl, viewerKind } from '../driveLib'
import { MarkdownViewer } from './MarkdownViewer'
import { MediaViewer } from './MediaViewer'
import { TextViewer } from './TextViewer'

// pdf.js is loaded when a PDF is opened.
const PdfBody = lazy(() => import('@/components/common/PdfViewer').then((module) => ({ default: module.PdfDocumentBody })))

type FrameProps = {
  open: boolean
  onClose: () => void
  /** The exit animation has finished. */
  onClosed?: () => void
}
type FileProps = {
  item: DriveItem
  /** The ready files of the list the file was opened from, in its order: ← and → go through them. */
  siblings: DriveItem[]
  ownerName: string
  driveName: string
  onNavigate: (item: DriveItem) => void
  onShare?: (item: DriveItem) => void
}
/** A file, or the `notice` that stands in for one that is loading or cannot be shown. */
export type FileViewerProps = FrameProps & (FileProps | { item?: undefined; notice: ReactNode })

/** What a click on the dark stage does not close the viewer on. */
const CONTENT = 'img, video, audio, canvas, a, button, p, [data-viewer-page]'

function NoPreview({ item, url }: { item: DriveItem; url: string }) {
  return (
    <div className="m-auto flex max-w-sm flex-col items-center gap-3 text-center text-sm text-white/80">
      <p>There is no preview for this file. Open its details or download it.</p>
      <a href={url} download={item.name} className={cn(buttonVariants({ variant: 'ghost' }), VIEWER_CONTROL)}>
        <Download /> Download
      </a>
    </div>
  )
}

function ImageBody({ item, url }: { item: DriveItem; url: string }) {
  const [failed, setFailed] = useState(false)
  if (failed) return <NoPreview item={item} url={url} />
  return <img src={url} alt={item.name} className="m-auto max-h-full max-w-full object-contain" onError={() => setFailed(true)} />
}

/** A control of the title bar: `title` is its name and its tooltip. */
function BarButton({ title, ...props }: ComponentProps<typeof Button> & { title: string }) {
  return (
    <Tip label={title} side="bottom">
      <Button type="button" variant="ghost" size="icon" aria-label={title} {...props} />
    </Tip>
  )
}

function FileBody({ item, url }: { item: DriveItem; url: string }) {
  const kind = viewerKind(item.media_type, item.name)
  switch (kind) {
    case 'image':
      return <ImageBody item={item} url={url} />
    case 'video':
    case 'audio':
      return <MediaViewer kind={kind} url={url} name={item.name} />
    case 'pdf':
      return (
        <Suspense fallback={<Spinner className="m-auto text-white/70" aria-label="Loading the PDF" />}>
          <PdfBody url={url} failed={<p className="m-auto text-center text-sm text-white/80">This PDF cannot be shown here. Download it to open it.</p>} />
        </Suspense>
      )
    case 'text':
      return <TextViewer url={url} name={item.name} byteSize={item.byte_size} />
    case 'markdown':
      return <MarkdownViewer url={url} name={item.name} byteSize={item.byte_size} />
    default:
      return <NoPreview item={item} url={url} />
  }
}

/**
 * The viewer of one file, over the page that opened it: a body for its kind on a dark backdrop, under an opaque
 * title bar with the name, Download, Share, Details and Close. Esc and a click on the backdrop close the details first, then the viewer.
 */
export function FileViewer(props: FileViewerProps) {
  const { open, onClose, onClosed, item } = props
  const { siblings, onNavigate } = item ? props : { siblings: [], onNavigate: undefined }
  const { workspace } = useWorkspace()
  const [details, setDetails] = useState(false)
  // A text selection that starts in the file and ends beside it is not a click on the backdrop.
  const pressedStage = useRef(false)
  const index = item ? siblings.findIndex((sibling) => sibling.id === item.id) : -1
  const previous = index > 0 ? siblings[index - 1] : undefined
  const next = index >= 0 ? siblings[index + 1] : undefined
  // Focus starts on the file, not on Close: its tooltip would open and take the first Esc.
  const stage = useRef<HTMLElement>(null)
  const dismiss = () => (details ? setDetails(false) : onClose())

  // On the popup, not on the window: Base UI stops the arrow keys there, and the keys of a dialog over the viewer stay out.
  const onKeyDown = (event: KeyboardEvent) => {
    if (!open || event.defaultPrevented || event.metaKey || event.ctrlKey || event.altKey) return
    const target = event.target
    // A player or a field uses the arrow keys itself.
    if (target instanceof HTMLElement && (target.isContentEditable || /^(INPUT|TEXTAREA|SELECT|VIDEO|AUDIO)$/.test(target.tagName))) return
    if (event.key === 'ArrowLeft' && previous) onNavigate?.(previous)
    else if (event.key === 'ArrowRight' && next) onNavigate?.(next)
    else return
    event.preventDefault()
  }

  const kind = item ? viewerKind(item.media_type, item.name) : 'notice'
  const url = item ? downloadUrl(workspace.id, item) : ''
  const onStage = (target: EventTarget) => target instanceof Element && !target.closest(CONTENT)
  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!next) dismiss()
      }}
      onOpenChangeComplete={(next) => {
        if (!next) onClosed?.()
      }}
    >
      <DialogContent
        mobileSheet={false}
        showCloseButton={false}
        initialFocus={stage}
        onKeyDown={onKeyDown}
        aria-label={item?.name ?? 'File'}
        data-viewer={kind}
        className="top-0 right-0 left-0 flex h-[var(--app-height,100svh)] max-h-[var(--app-height,100svh)] w-full max-w-none translate-x-0 translate-y-0 flex-col gap-0 overflow-hidden rounded-none bg-black/70 p-0 pr-[env(safe-area-inset-right,0px)] pb-[env(safe-area-inset-bottom,0px)] pl-[env(safe-area-inset-left,0px)] text-white ring-0 backdrop-blur-sm duration-150 motion-reduce:animate-none sm:max-w-none"
      >
        <header className="flex min-h-12 shrink-0 items-center gap-1 border-b bg-background px-3 pt-[env(safe-area-inset-top,0px)] text-foreground">
          <h1 className="min-w-0 flex-1 truncate px-1 text-[0.8125rem] font-semibold">{item?.name ?? 'File'}</h1>
          {item && siblings.length > 1 ? (
            <>
              <BarButton title="Previous file" disabled={!previous} onClick={() => previous && onNavigate?.(previous)}>
                <ArrowLeft2 />
              </BarButton>
              <BarButton title="Next file" disabled={!next} onClick={() => next && onNavigate?.(next)}>
                <ArrowRight2 />
              </BarButton>
            </>
          ) : null}
          {item ? (
            <>
              <Tip label="Download" side="bottom">
                <a href={url} download={item.name} aria-label="Download" className={buttonVariants({ variant: 'ghost', size: 'icon' })}>
                  <Download />
                </a>
              </Tip>
              {props.onShare ? (
                <BarButton title="Share" onClick={() => props.onShare?.(item)}>
                  <Export />
                </BarButton>
              ) : null}
              <BarButton title="Details" aria-pressed={details} onClick={() => setDetails(!details)}>
                <InfoCircle />
              </BarButton>
            </>
          ) : null}
          <BarButton title="Close" onClick={onClose}>
            <Close />
          </BarButton>
        </header>
        <div className="relative flex min-h-0 flex-1">
          <main
            ref={stage}
            tabIndex={-1}
            // a PDF scrolls in its own padding
            className={cn('flex min-h-0 min-w-0 flex-1 flex-col overflow-auto overscroll-contain outline-none', kind !== 'pdf' && 'p-2 sm:p-6')}
            onPointerDown={(event) => (pressedStage.current = onStage(event.target))}
            onClick={(event) => {
              if (pressedStage.current && onStage(event.target)) dismiss()
            }}
          >
            {item ? <FileBody key={item.id} item={item} url={url} /> : props.notice}
          </main>
          {item && details ? <DetailsPanel item={item} ownerName={props.ownerName} driveName={props.driveName} onClose={() => setDetails(false)} className="bg-background text-foreground" /> : null}
        </div>
      </DialogContent>
    </Dialog>
  )
}
