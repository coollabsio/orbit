import { lazy, Suspense, useEffect, useState } from 'react'
import { ArrowLeft2, ArrowRight2, Download, Export, InfoCircle, Xmark as Close } from 'reicon-react'
import type { DriveItem } from '@orbit/api/generated/types.gen'
import { Button, buttonVariants } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Spinner } from '@/components/ui/spinner'
import { Tip } from '@/components/common/Tip'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { DetailsPanel } from '../components/DetailsPanel'
import { downloadUrl, viewerKind } from '../driveLib'
import { MarkdownViewer } from './MarkdownViewer'
import { MediaViewer } from './MediaViewer'
import { TextViewer } from './TextViewer'

// pdf.js is loaded when a PDF is opened.
const PdfBody = lazy(() => import('@/components/common/PdfViewer').then((module) => ({ default: module.PdfDocumentBody })))

export type FileViewerProps = {
  item: DriveItem
  /** The ready files of the same folder, in the order of the list: ← and → go through them. */
  siblings: DriveItem[]
  ownerName: string
  driveName: string
  onNavigate: (item: DriveItem) => void
  onClose: () => void
  onShare?: (item: DriveItem) => void
}

function NoPreview({ item, url }: { item: DriveItem; url: string }) {
  return (
    <div className="m-auto flex max-w-sm flex-col items-center gap-3 text-center text-sm text-muted-foreground">
      <p>There is no preview for this file. Open its details or download it.</p>
      <a href={url} download={item.name} className={buttonVariants({ variant: 'outline' })}>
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

/** The full-screen viewer of one file: a body for its kind, and the name, Download, Share, Details and Close above it. */
export function FileViewer({ item, siblings, ownerName, driveName, onNavigate, onClose, onShare }: FileViewerProps) {
  const { workspace } = useWorkspace()
  const [details, setDetails] = useState(false)
  const url = downloadUrl(workspace.id, item)
  const kind = viewerKind(item.media_type, item.name)
  const index = siblings.findIndex((sibling) => sibling.id === item.id)
  const previous = index > 0 ? siblings[index - 1] : undefined
  const next = index >= 0 ? siblings[index + 1] : undefined

  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (event.defaultPrevented || event.metaKey || event.ctrlKey || event.altKey) return
      const target = event.target
      // A player or a field uses the arrow keys itself.
      if (target instanceof HTMLElement && (target.isContentEditable || /^(INPUT|TEXTAREA|SELECT|VIDEO|AUDIO)$/.test(target.tagName))) return
      if (event.key === 'ArrowLeft' && previous) onNavigate(previous)
      else if (event.key === 'ArrowRight' && next) onNavigate(next)
      else return
      event.preventDefault()
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [previous, next, onNavigate])

  let body
  if (kind === 'image') body = <ImageBody key={item.id} item={item} url={url} />
  else if (kind === 'video' || kind === 'audio') body = <MediaViewer key={item.id} kind={kind} url={url} name={item.name} />
  else if (kind === 'pdf') {
    body = (
      <Suspense fallback={<Spinner className="m-auto text-muted-foreground" aria-label="Loading the PDF" />}>
        <PdfBody
          key={item.id}
          url={url}
          className="bg-muted/40"
          failed={<p className="m-auto text-center text-sm text-muted-foreground">This PDF cannot be shown here. Download it to open it.</p>}
        />
      </Suspense>
    )
  } else if (kind === 'text') body = <TextViewer key={item.id} url={url} name={item.name} byteSize={item.byte_size} />
  else if (kind === 'markdown') body = <MarkdownViewer key={item.id} url={url} name={item.name} byteSize={item.byte_size} />
  else body = <NoPreview item={item} url={url} />

  return (
    <Dialog
      open
      onOpenChange={(next) => {
        // Escape (and a click outside) closes the details panel first, then the viewer.
        if (next) return
        if (details) setDetails(false)
        else onClose()
      }}
    >
      <DialogContent
        mobileSheet={false}
        showCloseButton={false}
        aria-label={item.name}
        data-viewer={kind}
        className="top-0 left-0 flex h-[var(--app-height,100svh)] max-h-[var(--app-height,100svh)] w-full max-w-none translate-x-0 translate-y-0 flex-col gap-0 overflow-hidden rounded-none bg-background p-0 text-foreground ring-0 duration-100 motion-reduce:animate-none sm:max-w-none">
      <header className="flex min-h-12 shrink-0 items-center gap-1 border-b px-3 pt-[env(safe-area-inset-top,0px)]">
        <Tip label="Close" side="bottom">
          <Button type="button" variant="ghost" size="icon" aria-label="Close" onClick={onClose}>
            <Close />
          </Button>
        </Tip>
        <h1 className="min-w-0 flex-1 truncate px-1 text-[0.8125rem] font-semibold">{item.name}</h1>
        {siblings.length > 1 ? (
          <>
            <Tip label="Previous file" side="bottom">
              <Button type="button" variant="ghost" size="icon" aria-label="Previous file" disabled={!previous} onClick={() => previous && onNavigate(previous)}>
                <ArrowLeft2 />
              </Button>
            </Tip>
            <Tip label="Next file" side="bottom">
              <Button type="button" variant="ghost" size="icon" aria-label="Next file" disabled={!next} onClick={() => next && onNavigate(next)}>
                <ArrowRight2 />
              </Button>
            </Tip>
          </>
        ) : null}
        <Tip label="Download" side="bottom">
          <a href={url} download={item.name} aria-label="Download" className={buttonVariants({ variant: 'ghost', size: 'icon' })}>
            <Download />
          </a>
        </Tip>
        {onShare ? (
          <Tip label="Share" side="bottom">
            <Button type="button" variant="ghost" size="icon" aria-label="Share" onClick={() => onShare(item)}>
              <Export />
            </Button>
          </Tip>
        ) : null}
        <Tip label="Details" side="bottom">
          <Button type="button" variant="ghost" size="icon" aria-label="Details" aria-pressed={details} onClick={() => setDetails(!details)}>
            <InfoCircle />
          </Button>
        </Tip>
      </header>
      <div className="relative flex min-h-0 flex-1">
        <main className="flex min-h-0 min-w-0 flex-1 flex-col overflow-auto p-2">{body}</main>
        {details ? <DetailsPanel item={item} ownerName={ownerName} driveName={driveName} onClose={() => setDetails(false)} /> : null}
      </div>
      </DialogContent>
    </Dialog>
  )
}
