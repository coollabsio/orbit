import { useState } from 'react'
import { toast } from 'sonner'
import { ArrowDown2 as ChevronDown, Code, DocumentDownload, Gallery, More, Printer, ShieldTick } from 'reicon-react'
import { cn } from 'cn'
import type { MailMessageView, MailPerson } from '@orbit/api/generated/types.gen'
import { Attachments } from '@/components/common/Attachments'
import { Modal } from '@/components/common/Modal'
import { Tip } from '@/components/common/Tip'
import { UserAvatar } from '@/components/common/UserAvatar'
import { Button } from '@/components/ui/button'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { Skeleton } from '@/components/ui/skeleton'
import { fullDate, timeOfDay } from '@/lib/format'
import { useSetSenderPref } from '@/features/mail/api/mutations'
import { useRawMessage } from '@/features/mail/api/queries'
import { useWorkspace } from '@/features/workspaces/workspaceContext'
import { deliverySummary } from '@/features/mail/mailStatus'
import { firstLine, mailAttachment, personName, problemText, rawMessageUrl, splitTextQuote } from '@/features/mail/mailLib'
import { DeliveryStatus } from './DeliveryStatus'
import { FileLinks } from './FileLinks'
import { MailHtmlFrame } from './MailHtmlFrame'
import { SafetyBanner } from './SafetyBanner'
import type { AvatarOf } from './useMailAvatar'

interface MessageItemProps {
  threadId: string
  message: MailMessageView
  expanded: boolean
  avatarOf: AvatarOf
  onToggle: () => void
  onPrint: () => void
}

const people = (list: MailPerson[]) => list.map((person) => (person.name ? `${person.name} <${person.address}>` : person.address)).join(', ')

function download(url: string) {
  const link = document.createElement('a')
  link.href = url
  link.download = ''
  link.rel = 'noopener'
  document.body.append(link)
  link.click()
  link.remove()
}

/** **Show original**: the message as received, headers and all. */
function OriginalMessage({ messageId, onClose }: { messageId: string; onClose: () => void }) {
  const raw = useRawMessage(messageId)
  return (
    <Modal title="Original message" description="The message as Orbit received it." onClose={onClose} className="sm:max-w-4xl">
      {raw.data ? (
        <>
          <pre className="max-h-[60vh] overflow-auto rounded-md border bg-muted/40 p-3 font-mono text-xs whitespace-pre-wrap break-all">{raw.data.text}</pre>
          {raw.data.truncated ? <p className="text-xs text-muted-foreground">Only the start is shown. Download the .eml file for the whole message.</p> : null}
        </>
      ) : raw.isError ? (
        <p role="alert" className="text-sm text-muted-foreground">
          {problemText(raw.error, 'The original message could not be loaded.')}
        </p>
      ) : (
        <Skeleton className="h-40 w-full" />
      )}
    </Modal>
  )
}

/** One message of a thread: a header that expands it, then the warnings, the body and the attachments. */
export function MessageItem({ threadId, message, expanded, avatarOf, onToggle, onPrint }: MessageItemProps) {
  const { workspace } = useWorkspace()
  const [imagesLoaded, setImagesLoaded] = useState(false)
  const [originalOpen, setOriginalOpen] = useState(false)
  /** The delivery line hides behind the details toggle; it shows by itself when something needs attention. */
  const [details, setDetails] = useState(false)
  /** Remote images the view removed, as the frame says (`null` until it does). */
  const [blocked, setBlocked] = useState<number | null>(null)
  const senderPref = useSetSenderPref()
  const loadImages = imagesLoaded || message.load_images_default
  const address = message.from?.address
  const name = personName(message.from)
  const date = message.sent_at ?? message.received_at
  const files = message.attachments.filter((attachment) => !attachment.inline).map((attachment) => mailAttachment(workspace.id, attachment))
  // the frame counts the remote images the view removed: no offer for a message without any
  const offerImages = message.has_html && !loadImages && (blocked ?? 0) > 0
  const deliveryLabel = message.delivery ? deliverySummary(message.delivery.recipients).label : null
  const deliveryProblem = deliveryLabel !== null && deliveryLabel !== 'Sending' && deliveryLabel !== 'Delivered'

  return (
    <div data-slot="mail-message" className={`pt-2.5 ${expanded ? 'pb-4' : 'pb-2.5'} [[data-slot=mail-message]+&]:border-t`} data-expanded={expanded || undefined}>
      <div className="flex items-start gap-1">
        <div
          className="-m-1 flex min-w-0 flex-1 cursor-pointer items-start gap-2.5 rounded-md p-1 transition-colors outline-none hover:bg-muted/45 focus-visible:ring-2 focus-visible:ring-ring/50 focus-visible:ring-inset"
          role="button"
          tabIndex={0}
          aria-expanded={expanded}
          onClick={onToggle}
          onKeyDown={(event) => {
            if (event.target !== event.currentTarget || (event.key !== 'Enter' && event.key !== ' ')) return
            event.preventDefault()
            onToggle()
          }}
        >
          <UserAvatar user={avatarOf(message.from, name, Boolean(message.delivery) || Boolean(message.auth.aligned_domain))} size={32} />
          <div className="flex min-w-0 flex-1 flex-col">
            <div className="flex min-w-0 items-baseline gap-2">
              <span className="min-w-0 flex-1 truncate text-[0.8125rem] leading-5 font-semibold text-foreground">{name}</span>
              <span className="shrink-0 text-xs leading-5 text-muted-foreground/70" title={new Date(message.received_at).toLocaleString()}>
                {fullDate(date)}, {timeOfDay(date)}
              </span>
            </div>
            <span className="flex min-w-0 items-center gap-1.5 text-xs leading-5 text-muted-foreground/70">
              <span className="truncate">{address}</span>
              {message.auth.aligned_domain ? (
                <span className="inline-flex shrink-0 items-center gap-0.5 text-muted-foreground" title="DMARC confirmed that the message comes from this domain.">
                  <ShieldTick className="size-3.5" />
                  {message.auth.aligned_domain}
                </span>
              ) : null}
            </span>
            {/* folded: the first line of the text under the address */}
            {expanded ? null : <span className="truncate text-[0.8125rem] leading-5 text-muted-foreground">{firstLine(message.body_text)}</span>}
          </div>
        </div>
        <DropdownMenu>
          <Tip label="Message actions">
            <DropdownMenuTrigger
              render={<Button variant="ghost" size="icon-sm" className="-mt-1 shrink-0 text-muted-foreground/70" aria-label="Message actions" data-print-hide="" />}
            >
              <More className="size-4" />
            </DropdownMenuTrigger>
          </Tip>
          <DropdownMenuContent align="end" className="w-auto min-w-40">
            <DropdownMenuItem onClick={() => setOriginalOpen(true)}>
              <Code />
              Show original
            </DropdownMenuItem>
            <DropdownMenuItem onClick={() => download(rawMessageUrl(workspace.id, message.id))}>
              <DocumentDownload />
              Download .eml
            </DropdownMenuItem>
            <DropdownMenuItem onClick={onPrint}>
              <Printer />
              Print
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </div>
      {expanded ? (
        <div className="animate-relation-enter motion-reduce:animate-none">
          <div className="mt-2 flex flex-col gap-0.5 pl-[42px] text-xs text-muted-foreground">
            {message.to.length > 0 || (message.delivery && !deliveryProblem) ? (
              <span className="flex min-w-0 items-center gap-1">
                {message.to.length > 0 ? <span className="truncate">To: {people(message.to)}</span> : null}
                {message.delivery && !deliveryProblem ? (
                  <Tip label={details ? 'Hide details' : 'Show details'}>
                    <button
                      type="button"
                      className="inline-flex size-5 shrink-0 items-center justify-center rounded outline-none hover:bg-muted/45 focus-visible:ring-2 focus-visible:ring-ring/50"
                      aria-expanded={details}
                      aria-label={details ? 'Hide details' : 'Show details'}
                      data-print-hide=""
                      onClick={() => setDetails(!details)}
                    >
                      <ChevronDown className={cn('size-3 transition-transform duration-150', details && 'rotate-180')} aria-hidden="true" />
                    </button>
                  </Tip>
                ) : null}
              </span>
            ) : null}
            {message.cc.length > 0 ? <span className="truncate">Cc: {people(message.cc)}</span> : null}
            {message.sender ? <span className="truncate">Sent by {message.sender}</span> : null}
          </div>
          {message.delivery && (details || deliveryProblem) ? <DeliveryStatus outboundId={message.delivery.outbound_id} recipients={message.delivery.recipients} /> : null}
          <SafetyBanner message={message} />
          {offerImages ? (
            <div data-print-hide="" className="mt-3 flex flex-wrap items-center gap-2 rounded-lg border px-2.5 py-1.5 text-[0.8125rem] text-muted-foreground">
              <Gallery className="size-4 shrink-0" />
              <span className="min-w-0 flex-1">Remote images are hidden.</span>
              <Button variant="outline" size="sm" onClick={() => setImagesLoaded(true)}>
                Load images
              </Button>
              {message.auth.dmarc === 'pass' && address ? (
                <Button
                  variant="ghost"
                  size="sm"
                  disabled={senderPref.isPending}
                  onClick={() =>
                    senderPref.mutate(
                      { address, load_images: true },
                      {
                        onSuccess: () => {
                          setImagesLoaded(true)
                          toast(`Images from ${address} now load at once.`)
                        },
                        onError: (error) => toast.error(problemText(error, 'The setting could not be saved.')),
                      },
                    )
                  }
                >
                  Always for this sender
                </Button>
              ) : null}
            </div>
          ) : null}
          <div className="mt-3">
            {message.has_html ? (
              <MailHtmlFrame messageId={message.id} loadImages={loadImages} title={message.subject || 'Message'} onBlockedImages={setBlocked} />
            ) : (
              <PlainBody text={message.body_text} />
            )}
          </div>
          {files.length > 0 ? <Attachments attachments={files} saveSource={(att) => ({ kind: 'mail_part', id: message.id, part_id: att.id })} /> : null}
          <FileLinks threadId={threadId} messageId={message.id} links={message.file_links} />
        </div>
      ) : null}
      {originalOpen ? <OriginalMessage messageId={message.id} onClose={() => setOriginalOpen(false)} /> : null}
    </div>
  )
}

/** A plain-text body; its trailing quote folds behind "•••", as in the HTML view. */
function PlainBody({ text }: { text: string }) {
  const [open, setOpen] = useState(false)
  const { body, quote } = splitTextQuote(text)
  return (
    <div className="flex flex-col items-start gap-2 text-sm leading-[1.6] break-words whitespace-pre-wrap text-foreground">
      <div>{body}</div>
      {quote ? (
        <>
          <Tip label={open ? 'Hide quoted text' : 'Show quoted text'}>
            <button
              type="button"
              aria-expanded={open}
              aria-label={open ? 'Hide quoted text' : 'Show quoted text'}
              data-print-hide=""
              className="h-[22px] rounded-full border bg-muted/50 px-2.5 text-xs leading-none tracking-widest text-muted-foreground transition-colors hover:bg-muted focus-visible:ring-2 focus-visible:ring-ring/50 focus-visible:outline-none"
              onClick={() => setOpen((value) => !value)}
            >
              •••
            </button>
          </Tip>
          {/* Folded only on screen: a printed message keeps its quote. */}
          <div className={`border-l-2 pl-3 text-muted-foreground ${open ? '' : 'hidden print:block'}`}>{quote}</div>
        </>
      ) : null}
    </div>
  )
}
